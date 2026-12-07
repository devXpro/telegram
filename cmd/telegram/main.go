// Command telegram is the Family Hub module "telegram": each person of a family connects their own Telegram account
// and reads and sends through their assistant. It reads the environment the hub's deployer gives every module
// (family-hub docs/CONTRACT.md) and the module's Telegram app from the secret files TG_API_ID and TG_API_HASH.
package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/internal/logx"
	"github.com/devXpro/telegram/internal/server"
	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/internal/vault"
)

// version is set at build time (-ldflags "-X main.version=…"); it is also the app version Telegram's Devices list
// shows.
var version = "1.0.0"

const listenAddr = ":8080" // http.port in hub-module.yaml

func main() {
	log := logx.New(os.Stdout, zapcore.InfoLevel)
	if err := run(log); err != nil {
		log.Error("telegram stopped", zap.Error(err))
		_ = log.Sync()
		os.Exit(1)
	}
}

func run(log *zap.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	kek, err := vault.LoadKEK(os.Getenv(contract.EnvKEKFile))
	if err != nil {
		return err
	}
	dbURL, err := readSecretFile(os.Getenv(contract.EnvDBURLFile))
	if err != nil {
		return errors.New("the database URL file cannot be read")
	}
	openCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	st, err := store.OpenMongo(openCtx, dbURL, databaseName(dbURL))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close(context.Background()) }()

	dialer, err := telegramApp(os.Getenv(contract.EnvSecretsDir), log)
	if err != nil {
		log.Warn("Telegram is not set up: logins and tools answer that it is unavailable", zap.String("why", err.Error()))
	}
	svc, err := core.New(core.Config{Store: st, KEK: kek, Dialer: dialer, Log: log,
		Module: os.Getenv(contract.EnvModuleID), Issuer: os.Getenv(contract.EnvIssuer)})
	if err != nil {
		return err
	}
	defer svc.Close()
	v, err := contract.NewVerifierFromEnv()
	if err != nil {
		return err
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	go svc.Run(runCtx)

	h := server.New(server.Config{Service: svc, Verifier: v, Log: log, Version: version})
	srv := &http.Server{Addr: listenAddr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("telegram listening", zap.String("addr", listenAddr), zap.Bool("telegram_app", dialer != nil),
		zap.String("version", version))
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelShutdown()
	return srv.Shutdown(shutdown)
}

// telegramApp returns the Dialer of the hub's Telegram app (the secret files TG_API_ID and TG_API_HASH), or nil and
// why not. The values themselves are never logged.
func telegramApp(dir string, log *zap.Logger) (tgclient.Dialer, error) {
	if dir == "" {
		return nil, errors.New("no secrets directory")
	}
	rawID, err := readSecretFile(filepath.Join(dir, "TG_API_ID"))
	if err != nil {
		return nil, errors.New("the file TG_API_ID cannot be read")
	}
	hash, err := readSecretFile(filepath.Join(dir, "TG_API_HASH"))
	if err != nil || hash == "" {
		return nil, errors.New("the file TG_API_HASH cannot be read or is empty")
	}
	id, err := strconv.Atoi(rawID)
	if err != nil || id <= 0 {
		return nil, errors.New("TG_API_ID is not a positive number")
	}
	d, err := tgclient.New(tgclient.Config{AppID: id, AppHash: hash, Version: version, Log: log})
	if err != nil {
		return nil, err
	}
	return d, nil
}

func readSecretFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("no path")
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the deployer's secret files
	return strings.TrimSpace(string(raw)), err
}

// databaseName is the database the URL names, else store.DefaultDatabase.
func databaseName(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		if name := strings.Trim(u.Path, "/"); name != "" {
			return name
		}
	}
	return store.DefaultDatabase
}
