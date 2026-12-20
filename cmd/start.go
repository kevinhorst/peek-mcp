package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/kevinhorst/peek-mcp/claude"
	"github.com/kevinhorst/peek-mcp/config"
	"github.com/kevinhorst/peek-mcp/control"
	"github.com/kevinhorst/peek-mcp/events"
	"github.com/kevinhorst/peek-mcp/index"
	"github.com/kevinhorst/peek-mcp/session"
	"github.com/kevinhorst/peek-mcp/state"
	"github.com/kevinhorst/peek-mcp/telemetry"
	"github.com/kevinhorst/peek-mcp/tools"
	"github.com/kevinhorst/peek-mcp/watcher"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TODO: abort if neither claudeHome nor codexHome are set
var startCmd = &cobra.Command{
	Use:               "start",
	Short:             "Start the peek-mcp server",
	Long:              `Start the peek-mcp MCP server with the given configuration.`,
	CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	Run: func(cmd *cobra.Command, args []string) {
		startedAt := time.Now()
		applyEnvFallbacks(cmd)
		overriddenKeys := changedConfigKeys(cmd)
		configPath := config.DefaultPath()
		configFile, err := config.Load(configPath)
		if err != nil {
			slog.Warn("start: Ignoring invalid config file", "path", configPath, "err", err)
			configFile = &config.File{}
		}
		applyConfigFileFallbacks(cmd, configFile)
		warnMaxOutputTokens()
		setGcDefault()
		flags := cmd.Flags()
		logLevel, _ := flags.GetString("log-level")
		transport, _ := flags.GetString("transport")
		port, _ := flags.GetInt("port")
		depth, _ := flags.GetInt("depth")
		claudeHome, _ := flags.GetString("claude-home")
		codexHome, _ := flags.GetString("codex-home")
		coworkHome, _ := flags.GetString("cowork-home")
		stateDirPath, _ := flags.GetString("state-dir")
		stateRetentionDays, _ := flags.GetInt("state-retention-days")
		snapshotRetentionDays, _ := flags.GetInt("snapshot-retention-days")
		controlPort, _ := flags.GetInt("control-port")
		controlToken, _ := flags.GetString("control-token")
		backLink, _ := flags.GetString("back-link")
		watchWindowDays := intFlagForTransport(flags, "watch-window-days", stdioWatchWindowDays, transport)
		watchWindow := time.Duration(watchWindowDays) * 24 * time.Hour
		keepaliveSec := intFlagForTransport(flags, "cache-keepalive-sec", stdioCacheKeepaliveSec, transport)
		keepalive := time.Duration(keepaliveSec) * time.Second
		memoryLimitMb, _ := flags.GetUint("memory-limit-mb")

		level := slog.LevelInfo
		switch logLevel {
		case "debug":
			level = slog.LevelDebug
		case "warn":
			level = slog.LevelWarn
		case "error":
			level = slog.LevelError
		}
		slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
		defer cancel()

		var agents []session.Agent
		if claudeHome != "" || coworkHome != "" {
			agents = append(agents, session.AgentClaude)
		}
		if codexHome != "" {
			agents = append(agents, session.AgentCodex)
		}

		broker := events.NewBroker()
		store := session.NewStore(depth, broker, agents...)
		if coworkHome != "" {
			store.DesktopStoreDir = filepath.Join(coworkHome, desktopSessionStoreName)
		}
		if claudeHome != "" {
			store.RegistryDir = filepath.Join(claudeHome, registryDirName)
		}

		var telemetryStore *telemetry.Store
		if controlPort > 0 {
			telemetryStore = telemetry.NewStore()
		}

		var stateDir *state.Dir
		if stateDirPath != "" {
			stateDir = state.NewDir(stateDirPath)
			store.StateDir = stateDir
			go runStateGc(ctx, stateDir, stateRetentionDays, snapshotRetentionDays)
		}
		if telemetryStore != nil {
			telemetryStore.StateDir = stateDir
		}
		differ := watcher.NewDiffer(broker, store, stateDir)
		loader := watcher.NewTurnLoader(newParserByAgent())
		var indexer *index.Indexer
		if claudeHome != "" {
			indexer = index.NewIndexer(loader, filepath.Join(claudeHome, claude.ProjectsDir), stateDir, store)
		}

		info := tools.InstanceInfo{
			PID:       os.Getpid(),
			PPID:      os.Getppid(),
			Transport: transport,
			Version:   Version(),
			StartedAt: startedAt,
		}
		invocations := tools.NewInvocationCounter(info, stateDir)
		invocations.Persist()
		defer invocations.Persist()

		deps := &warmDeps{
			claudeHome:       claudeHome,
			codexHome:        codexHome,
			coworkHome:       coworkHome,
			differ:           differ,
			indexer:          indexer,
			invocations:      invocations,
			memoryLimitBytes: uint64(memoryLimitMb) << 20,
			stateDir:         stateDir,
			store:            store,
		}
		var warm *warmSet
		warmUp := func(window time.Duration) { warm = startWarmSet(ctx, deps, window) }
		coolDown := func() { warm.stop(deps) }
		lifecycle := tools.NewLifecycle(
			coolDown,
			keepalive,
			invocations.SetState,
			warmUp,
			watchWindow,
		)
		lifecycle.Start()
		if stateDir != nil {
			defer stateDir.RemoveInstanceStore(invocations.Id())
		}

		hooks := &server.Hooks{}
		hooks.AddAfterInitialize(func(ctx context.Context, id any, message *mcp.InitializeRequest, result *mcp.InitializeResult) {
			invocations.AddClient(strings.TrimSpace(message.Params.ClientInfo.Name + " " + message.Params.ClientInfo.Version))
		})
		srv := server.NewMCPServer("peek-mcp", Version(),
			server.WithToolCapabilities(true),
			server.WithResourceCapabilities(false, true),
			server.WithHooks(hooks),
		)

		var detector *telemetry.Detector
		boundControlPort := 0
		if controlPort > 0 {
			controlLn, err := listenLoopback(controlPort, controlPortWalkEnd(controlPort, flags.Changed("control-port")))
			if err != nil {
				slog.Error("control server error", "err", err)
				os.Exit(1)
			}

			boundPort := controlLn.Addr().(*net.TCPAddr).Port
			boundControlPort = boundPort
			if claudeHome != "" {
				detector = telemetry.NewDetector(boundPort, filepath.Join(claudeHome, "settings.json"))
				exportStatus := detector.Status()
				slog.Info("telemetry export", "status", exportStatus.State, "detail", exportStatus.Detail)
			}

			controlOpts := &control.Options{
				Store:          store,
				Broker:         broker,
				Telemetry:      telemetryStore,
				Detector:       detector,
				Differ:         differ,
				Loader:         loader,
				Token:          controlToken,
				Version:        Version(),
				Depth:          depth,
				StartedAt:      startedAt,
				StateDir:       stateDir,
				Invocations:    invocations,
				ConfigPath:     configPath,
				OverriddenKeys: overriddenKeys,
				Config: control.Config{
					Transport:             transport,
					Port:                  port,
					Depth:                 depth,
					ClaudeHome:            claudeHome,
					CodexHome:             codexHome,
					CoworkHome:            coworkHome,
					StateDir:              stateDirPath,
					StateRetentionDays:    stateRetentionDays,
					SnapshotRetentionDays: snapshotRetentionDays,
					ControlPort:           boundPort,
					TokenSet:              controlToken != "",
					LogLevel:              logLevel,
					BackLink:              backLink,
				},
			}
			if transport == "http" {
				controlOpts.Restart = func() {
					exe, err := os.Executable()
					if err != nil {
						slog.Error("restart: executable lookup failed", "err", err)
						return
					}
					if err := restartProcess(exe); err != nil {
						slog.Error("restart: exec failed", "err", err)
					}
				}
			}
			controlServer, err := control.New(controlOpts)
			if err != nil {
				slog.Error("control server init error", "err", err)
				os.Exit(1)
			}

			controlHTTP := &http.Server{Handler: controlServer.Handler()}
			go func() {
				<-ctx.Done()
				controlHTTP.Shutdown(context.Background())
			}()
			go func() {
				slog.Info("control server listening", "addr", "http://"+controlLn.Addr().String())
				if err := controlHTTP.Serve(controlLn); !errors.Is(err, http.ErrServerClosed) {
					slog.Error("control server error", "err", err)
					os.Exit(1)
				}
			}()
		}

		tools.Register(
			invocations,
			detector,
			differ,
			indexer,
			lifecycle,
			loader,
			srv,
			store,
			telemetryStore,
		)

		switch transport {
		case "stdio":
			if err := server.ServeStdio(srv); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("stdio server error", "err", err)
				os.Exit(1)
			}
		case "http":
			httpSrv := server.NewStreamableHTTPServer(srv)

			mux := http.NewServeMux()
			mux.HandleFunc("GET /healthz", healthzHandler(claudeHome, codexHome, boundControlPort, store))
			mux.Handle("/", requestLogger(httpSrv))

			addr := fmt.Sprintf("127.0.0.1:%d", port)
			slog.Info("peek-mcp listening", "addr", fmt.Sprintf("http://%s/mcp", addr))

			httpServer := &http.Server{
				Addr:    addr,
				Handler: mux,
			}

			go func() {
				<-ctx.Done()
				httpServer.Shutdown(context.Background())
			}()

			if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				slog.Error("server error", "err", err)
				os.Exit(1)
			}
		default:
			slog.Error("unknown transport", "transport", transport)
			os.Exit(1)
		}
	},
}

func init() {
	flags := startCmd.Flags()
	flags.String("transport", "http", "Transport: http or stdio")
	flags.Int("port", 4244, "HTTP port (http transport only)")
	flags.Int("depth", 20, "Turns kept in memory per session and per subagent; older turns are re-read from the transcript on request")
	flags.String("claude-home", defaultHome(".claude"), "Claude Code session root")
	flags.String("codex-home", defaultHome(".codex"), "Codex session root")
	flags.String("cowork-home", defaultCoworkHome(), "Claude Desktop Cowork data root (empty disables; macOS default set automatically)")
	flags.String("state-dir", filepath.Join(defaultHome(".peek"), "state"), "State directory for diff pins/snapshots and plan revisions (empty disables persistence)")
	flags.Int("state-retention-days", 90, "Days to keep per-session state before GC removes it (0 disables)")
	flags.Int("watch-window-days", 14, "How far back peek ingests transcripts and watches directories for live activity (0 = everything; stdio defaults to 3; macOS holds one fd per watched file)")
	flags.Int("cache-keepalive-sec", 0, "Seconds an instance stays loaded after its last tool call before it closes its watchers and frees its session store (0 = always loaded; stdio defaults to 3600)")
	flags.Uint("memory-limit-mb", 0, "Memory peek may use in MB; above it the turns of the least recently active sessions leave memory and are re-read from the transcript on request (0 = no limit)")
	flags.Int("snapshot-retention-days", 14, "Days to keep diff snapshots before GC removes them; session dirs and plans follow state-retention-days (0 disables)")
	flags.Int("control-port", controlPortBase, "Control server start port; walks up to +57 if taken (dashboard + JSON API + SSE); 0 disables")
	flags.String("control-token", "", "Optional bearer token protecting the control server")
	flags.String("back-link", "", "URL of an external dashboard the control server nav links back to (empty hides the link)")
	flags.String("log-level", "info", "Log level: debug, info, warn, error")

	rootCmd.AddCommand(startCmd)
}

func runStateGc(ctx context.Context, stateDir *state.Dir, retentionDays, snapshotRetentionDays int) {
	retention := time.Duration(retentionDays) * 24 * time.Hour
	snapshotRetention := time.Duration(snapshotRetentionDays) * 24 * time.Hour
	stateDir.Gc(retention, snapshotRetention)
	stateDir.PruneInstanceStores(control.ProcessAlive)

	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			stateDir.Gc(retention, snapshotRetention)
			stateDir.PruneInstanceStores(control.ProcessAlive)
		}
	}
}

func awaitInitialLoad(ctx context.Context, store *session.Store, loads []<-chan struct{}, startedAt time.Time) bool {
	for _, loaded := range loads {
		select {
		case <-ctx.Done():
			return false
		case <-loaded:
		}
	}

	store.MarkReady()
	slog.Info("awaitInitialLoad: Initial session load complete", "sessions", len(store.List()), "took", time.Since(startedAt).Round(time.Millisecond))
	return true
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		r.Body = io.NopCloser(io.TeeReader(r.Body, &buf))
		rw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rw, r)
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", rw.code)
		if buf.Len() > 0 {
			slog.Debug("http body", "body", buf.String())
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.code = code
	sw.ResponseWriter.WriteHeader(code)
}

var envFallbacks = map[string]string{
	"transport":               "PEEK_TRANSPORT",
	"port":                    "PEEK_PORT",
	"depth":                   "PEEK_DEPTH",
	"claude-home":             "PEEK_CLAUDE_HOME",
	"codex-home":              "PEEK_CODEX_HOME",
	"cowork-home":             "PEEK_COWORK_HOME",
	"state-dir":               "PEEK_STATE_DIR",
	"state-retention-days":    "PEEK_STATE_RETENTION_DAYS",
	"watch-window-days":       "PEEK_WATCH_WINDOW_DAYS",
	"cache-keepalive-sec":     "PEEK_CACHE_KEEPALIVE_SEC",
	"memory-limit-mb":         "PEEK_MEMORY_LIMIT_MB",
	"snapshot-retention-days": "PEEK_SNAPSHOT_RETENTION_DAYS",
	"control-port":            "PEEK_CONTROL_PORT",
	"control-token":           "PEEK_CONTROL_TOKEN",
	"back-link":               "PEEK_BACK_LINK",
	"log-level":               "PEEK_LOG_LEVEL",
}

var pathFlags = map[string]bool{
	"claude-home": true,
	"codex-home":  true,
	"cowork-home": true,
	"state-dir":   true,
}

// coworkStoreNames: the Cowork session store is mid-rename; both names can coexist.
var coworkStoreNames = []string{"local-agent-mode-sessions", "claude-code-sessions"}

func defaultCoworkHome() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Library", "Application Support", "Claude")
}

func isCoworkTranscriptPath(path string) bool {
	return strings.Contains(filepath.ToSlash(path), "/.claude/projects/")
}

const (
	// desktopSessionStoreName is the Desktop's session record store under the cowork home; its records carry the lineage.
	desktopSessionStoreName    = "claude-code-sessions"
	gcPercent                  = 50
	recommendedMaxOutputTokens = 50_000
	// registryDirName holds the CLI's pid files under the Claude home.
	registryDirName        = "sessions"
	stdioCacheKeepaliveSec = 3600
	stdioWatchWindowDays   = 3
)

// setGcDefault keeps the heap goal near the live heap unless GOGC sets its own; session.MemoryCap bounds the memory.
func setGcDefault() {
	if _, isSet := os.LookupEnv("GOGC"); !isSet {
		debug.SetGCPercent(gcPercent)
	}
}

func warnMaxOutputTokens() {
	val, ok := os.LookupEnv("MAX_MCP_OUTPUT_TOKENS")
	if !ok {
		slog.Warn("MAX_MCP_OUTPUT_TOKENS is not set; large responses may be truncated — run 'peek-mcp setup' to configure automatically")
		return
	}
	if n, err := strconv.Atoi(val); err == nil && n < recommendedMaxOutputTokens {
		slog.Warn("MAX_MCP_OUTPUT_TOKENS is below recommended minimum", "current", n, "recommended", recommendedMaxOutputTokens)
	}
}

func applyEnvFallbacks(cmd *cobra.Command) {
	for flag, env := range envFallbacks {
		if !cmd.Flags().Changed(flag) {
			if val, ok := os.LookupEnv(env); ok {
				cmd.Flags().Set(flag, val)
			}
		}
	}
	// Expand ~ and $HOME in path flags regardless of source (flag, env, or manifest).
	for flag := range pathFlags {
		val, _ := cmd.Flags().GetString(flag)
		if expanded := expandHome(val); expanded != val {
			cmd.Flags().Set(flag, expanded)
		}
	}
}

func applyConfigFileFallbacks(cmd *cobra.Command, file *config.File) {
	for flag, value := range file.FlagValues() {
		if !cmd.Flags().Changed(flag) {
			cmd.Flags().Set(flag, value)
		}
	}
}

func changedConfigKeys(cmd *cobra.Command) map[string]bool {
	changed := make(map[string]bool)
	for _, key := range config.EditableKeys {
		changed[key] = cmd.Flags().Changed(key)
	}
	return changed
}

func healthzHandler(claudeHome, codexHome string, controlPort int, store *session.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"version":     Version(),
			"claudeHome":  claudeHome,
			"codexHome":   codexHome,
			"controlPort": controlPort,
			"ready":       store.IsReady(),
		})
	}
}

// intFlagForTransport reads an int flag whose default differs for stdio:
// left unset by flag and environment, it yields stdioValue there.
func intFlagForTransport(flags *pflag.FlagSet, name string, stdioValue int, transport string) int {
	value, _ := flags.GetInt(name)
	isStdioDefault := transport == "stdio" && !flags.Changed(name)
	if isStdioDefault {
		return stdioValue
	}
	return value
}

func defaultHome(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join("~", name)
	}
	return filepath.Join(home, name)
}
