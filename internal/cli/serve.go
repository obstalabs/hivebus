package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/store"
	"github.com/spf13/cobra"
)

// WO-22: in-flight requests get ten seconds on shutdown
const shutdownTimeout = 10 * time.Second

// WO-522@v1: where earlier versions kept artifacts, whatever --db named
var earlierArtifactsDir = filepath.Join(".", ".hivebus", "artifacts")

// WO-22: runs the HTTP runtime
func newServeCommand() *cobra.Command {
	var listenAddr string
	var dbPath string
	var artifactsDir string
	var tokensFile string
	var authDisabled bool

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the v0 Hivebus HTTP runtime",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// WO-522@v1: SQLite reads "file:" and "?" as more than a name, and what it makes from them is not private
			if strings.HasPrefix(dbPath, "file:") || strings.Contains(dbPath, "?") {
				return fmt.Errorf(`--db takes the path of a file, not a "file:" address or a name with "?": %q`, dbPath)
			}
			// WO-522@v3: the event log is a file; SQLite keeps this name in memory and drops it on exit
			if dbPath == ":memory:" {
				return errors.New(`--db takes the path of a file, not ":memory:", which keeps nothing`)
			}
			if dbPath == "" {
				dbPath = filepath.Join(".", ".hivebus", "events.db")
			}
			// WO-95@v4: from here on one path, the one the system reads, for the database and what sits next to it
			dbPath, err := physicalPath(dbPath)
			if err != nil {
				return fmt.Errorf("database path: %w", err)
			}
			// WO-488@v1: artifacts sit next to the database, not in whatever folder `serve` was started in
			var earlier []string // WO-522@v1: a folder an earlier version left, made private like the one in use
			if artifactsDir == "" {
				artifactsDir = filepath.Join(filepath.Dir(dbPath), "artifacts")
				if note := leftBehind(artifactsDir); note != "" {
					if _, err := fmt.Fprintln(cmd.ErrOrStderr(), note); err != nil {
						return err
					}
				}
			}
			resolved, err := physicalPath(artifactsDir) // WO-95@v3: what is reported is the folder that is used
			if err != nil {
				return fmt.Errorf("artifacts directory: %w", err)
			}
			artifactsDir = resolved
			// WO-522@v2: whichever folder is in use
			if folder, found := earlierFolder(artifactsDir); found {
				earlier = append(earlier, folder)
			}

			return runServe(
				cmd.Context(),
				cmd.OutOrStdout(),
				listenAddr,
				dbPath,
				artifactsDir,
				tokensFile,
				authDisabled,
				// WO-522@v4: once the database has opened
				func() error {
					for _, note := range keepPrivate(dbPath, append(earlier, artifactsDir)...) {
						if _, err := fmt.Fprintln(cmd.ErrOrStderr(), note); err != nil {
							return err
						}
					}
					return nil
				},
			)
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", "127.0.0.1:7081", "Listen address for the HTTP runtime")
	cmd.Flags().StringVar(&dbPath, "db", "", "Path to the SQLite event log")
	// WO-488@v1: the help text names the default
	cmd.Flags().StringVar(&artifactsDir, "artifacts-dir", "", "Path to the local artifact store (default: the folder artifacts next to the database)")
	cmd.Flags().StringVar(&tokensFile, "tokens-file", "", "Path to a JSON file containing hashed operator and worker tokens for local auth fallback")
	cmd.Flags().BoolVar(&authDisabled, "auth-disabled", false, "Disable runtime auth explicitly for local development")

	return cmd
}

// WO-488@v1: says where artifacts stayed for a user whose folder was in the current directory. It is not read from
// there unless --artifacts-dir names it.
func leftBehind(folder string) string {
	old := earlierArtifactsDir
	oldInfo, err := os.Stat(old)
	if err != nil || !oldInfo.IsDir() {
		return ""
	}
	if newInfo, err := os.Stat(folder); err == nil && os.SameFile(oldInfo, newInfo) {
		return ""
	}
	oldPath, oldErr := filepath.Abs(old)
	newPath, newErr := filepath.Abs(folder)
	if oldErr != nil || newErr != nil || oldPath == newPath {
		return ""
	}
	return fmt.Sprintf("note: artifacts are kept next to the database, in %q. The folder %q is not read; "+
		"to keep using it, pass --artifacts-dir.", newPath, oldPath)
}

// WO-522@v2: the folder an earlier version kept artifacts in, when it is not the one in use. It and the folder above it
// must be ordinary folders: through a link planted there, keeping it private would change what the link points to.
func earlierFolder(inUse string) (string, bool) {
	for _, path := range []string{filepath.Dir(earlierArtifactsDir), earlierArtifactsDir} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return "", false
		}
	}
	old, oldErr := os.Stat(earlierArtifactsDir)
	current, currentErr := os.Stat(inUse)
	if oldErr == nil && currentErr == nil && os.SameFile(old, current) {
		return "", false
	}
	return earlierArtifactsDir, true
}

// WO-22: runs the HTTP server over the event store
func runServe(
	ctx context.Context,
	out io.Writer,
	listenAddr string,
	dbPath string,
	artifactsDir string,
	tokensFile string,
	authDisabled bool,
	opened func() error,
) error {
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close()
	}()

	// WO-522@v5: before the artifact store, whose failure must not leave the database open to others
	if err := opened(); err != nil {
		return err
	}
	artifacts, err := artifact.Open(artifactsDir)
	if err != nil {
		return err
	}

	keys, err := loadKeyStore(tokensFile, authDisabled)
	if err != nil {
		return err
	}

	workOrders, err := loadWorkOrderBridgeFromEnv(authDisabled)
	if err != nil {
		return err
	}

	handler := runtime.NewHandlerWithOptions(
		st,
		artifacts,
		keys,
		runtime.HandlerOptions{
			WorkOrders: workOrders,
		},
	)

	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
	}()

	server := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- server.Serve(listener)
	}()

	if _, err := io.WriteString(out, "hivebus listening on "+listener.Addr().String()+"\n"); err != nil {
		return err
	}

	signalCtx, stop := signalNotifyContext(ctx)
	defer stop()

	select {
	case err := <-serveErrCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-signalCtx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return err
		}
		err := <-serveErrCh
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func loadWorkOrderBridgeFromEnv(authDisabled bool) (runtime.WorkOrderBridge, error) {
	// WO-108: local auth-disabled serve should not require the optional Workledger bridge.
	if authDisabled {
		return nil, nil
	}

	apiKey := strings.TrimSpace(os.Getenv("WORKLEDGER_API_KEY"))
	if apiKey == "" {
		return nil, nil
	}

	baseURL := strings.TrimSpace(os.Getenv("WORKLEDGER_URL"))
	if baseURL == "" {
		host := strings.TrimSpace(os.Getenv("WORKLEDGER_HOST"))
		if host == "" {
			return nil, errors.New("WORKLEDGER_API_KEY requires WORKLEDGER_URL or WORKLEDGER_HOST")
		}
		baseURL = "https://" + host + "/api/v1"
	}

	return runtime.NewWorkledgerHTTPBridge(baseURL, apiKey)
}

// WO-27: loads runtime credentials; two configured sources are refused
func loadKeyStore(tokensFile string, authDisabled bool) (*runtime.KeyStore, error) {
	envTokensJSON := os.Getenv("HIVEBUS_TOKENS_JSON")
	envTokensFile := os.Getenv("HIVEBUS_TOKENS_FILE")
	envVerifyKey := os.Getenv("HIVEBUS_API_VERIFY_KEY")

	var configuredSources int
	if tokensFile != "" {
		configuredSources++
	}
	if envTokensJSON != "" {
		configuredSources++
	}
	if envTokensFile != "" {
		configuredSources++
	}
	if strings.TrimSpace(envVerifyKey) != "" {
		configuredSources++
	}
	if configuredSources > 1 {
		return nil, errors.New("configure auth from exactly one source: --tokens-file, HIVEBUS_TOKENS_FILE, HIVEBUS_TOKENS_JSON, or HIVEBUS_API_VERIFY_KEY")
	}
	if authDisabled {
		if configuredSources > 0 {
			return nil, errors.New("cannot combine --auth-disabled with token configuration")
		}
		return nil, nil
	}

	if tokensFile == "" {
		tokensFile = envTokensFile
	}
	switch {
	case tokensFile != "":
		return runtime.LoadKeyStore(tokensFile)
	case envTokensJSON != "":
		return runtime.ParseKeyStore([]byte(envTokensJSON))
	case strings.TrimSpace(envVerifyKey) != "":
		return runtime.NewSignedKeyStore(envVerifyKey)
	case strings.TrimSpace(runtime.BuiltInAPIVerifyKey) != "":
		return runtime.NewSignedKeyStore(runtime.BuiltInAPIVerifyKey)
	default:
		return nil, errors.New("auth requires HIVEBUS_API_VERIFY_KEY, a build-time verify key, or token configuration unless --auth-disabled is set")
	}
}
