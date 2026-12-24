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
			if dbPath == "" {
				dbPath = filepath.Join(".", ".hivebus", "events.db")
			}
			if artifactsDir == "" {
				artifactsDir = filepath.Join(".", ".hivebus", "artifacts")
			}

			return runServe(
				cmd.Context(),
				cmd.OutOrStdout(),
				listenAddr,
				dbPath,
				artifactsDir,
				tokensFile,
				authDisabled,
			)
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", "127.0.0.1:7081", "Listen address for the HTTP runtime")
	cmd.Flags().StringVar(&dbPath, "db", "", "Path to the SQLite event log")
	cmd.Flags().StringVar(&artifactsDir, "artifacts-dir", "", "Path to the local artifact store")
	cmd.Flags().StringVar(&tokensFile, "tokens-file", "", "Path to a JSON file of hashed operator and worker tokens; workers authenticate with these")
	cmd.Flags().BoolVar(&authDisabled, "auth-disabled", false, "Disable runtime auth explicitly for local development")

	return cmd
}

// WO-417: without auth anyone who can connect is trusted, so the address is checked before anything listens,
// and the address that was checked is the one listened on.
func loopbackAddress(listenAddr string) (string, error) {
	address, err := net.ResolveTCPAddr("tcp", listenAddr)
	if err != nil {
		return "", fmt.Errorf("--auth-disabled: %w", err)
	}
	if !address.IP.IsLoopback() {
		return "", fmt.Errorf("--auth-disabled needs a local --listen address such as 127.0.0.1:7081, not %q", listenAddr)
	}
	return address.String(), nil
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
) error {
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

	if authDisabled {
		if listenAddr, err = loopbackAddress(listenAddr); err != nil {
			return err
		}
	}

	// WO-425@v4: after everything that can refuse the start, and before anything listens.
	st, _, err := store.OpenForServing(context.WithoutCancel(ctx), dbPath, authDisabled, time.Now(), out)
	if err != nil {
		return err
	}
	defer func() {
		_ = st.Close()
	}()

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

// WO-108: serving without auth needs no work order bridge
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
// WO-424@v2: two token sources are refused; a verification key in the environment is accepted beside one.
func loadKeyStore(tokensFile string, authDisabled bool) (*runtime.KeyStore, error) {
	envTokensJSON := os.Getenv("HIVEBUS_TOKENS_JSON")
	envTokensFile := os.Getenv("HIVEBUS_TOKENS_FILE")
	envVerifyKey := strings.TrimSpace(os.Getenv("HIVEBUS_API_VERIFY_KEY"))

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
	if configuredSources > 1 {
		return nil, errors.New("configure tokens from one source only: --tokens-file, HIVEBUS_TOKENS_FILE, or HIVEBUS_TOKENS_JSON")
	}
	if authDisabled {
		if configuredSources > 0 || envVerifyKey != "" {
			return nil, errors.New("cannot combine --auth-disabled with token configuration")
		}
		return nil, nil
	}

	if tokensFile == "" {
		tokensFile = envTokensFile
	}
	var keys *runtime.KeyStore
	var err error
	switch {
	case tokensFile != "":
		keys, err = runtime.LoadKeyStore(tokensFile)
	case envTokensJSON != "":
		keys, err = runtime.ParseKeyStore([]byte(envTokensJSON))
	}
	if err != nil {
		return nil, err
	}

	// WO-424@v2: a built-in key is not added to a token store; only one set for this run is.
	switch {
	case keys != nil && envVerifyKey != "":
		if err := keys.AcceptSignedKeys(envVerifyKey); err != nil {
			return nil, err
		}
		return keys, nil
	case keys != nil:
		return keys, nil
	case envVerifyKey != "":
		return runtime.NewSignedKeyStore(envVerifyKey)
	case strings.TrimSpace(runtime.BuiltInAPIVerifyKey) != "":
		return runtime.NewSignedKeyStore(runtime.BuiltInAPIVerifyKey)
	default:
		return nil, errors.New("auth requires HIVEBUS_API_VERIFY_KEY, a build-time verify key, or token configuration unless --auth-disabled is set")
	}
}
