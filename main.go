package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
	"mattermost-helper/internal/web"
)

type syncAdapter struct {
	m *syncmgr.Manager
}

func (a syncAdapter) SyncNow(ctx context.Context) (any, error) {
	return a.m.SyncNow(ctx), nil
}

func (a syncAdapter) Reload(conn config.ResolvedConnection) {
	a.m.Reload(conn)
}

func (a syncAdapter) Status() any {
	return a.m.Status()
}

func main() {
	demoFlag := flag.Bool("demo", false, "run with realistic sample data and zero Mattermost network calls")
	hostFlag := flag.String("host", "", "bind host (overrides MM_HOST, default 127.0.0.1)")
	portFlag := flag.Int("port", -1, "bind port (overrides MM_PORT, default 8787; 0 for ephemeral)")
	dataDirFlag := flag.String("data-dir", "", "data directory (overrides MM_DATA_DIR)")
	headlessFlag := flag.Bool("headless", false, "run HTTP server without opening a desktop window")
	flag.Parse()

	if err := config.LoadDotEnv(); err != nil {
		log.Printf("warning: failed to load .env: %v", err)
	}
	env := config.LoadEnv()

	if *demoFlag {
		env.DemoMode = true
	}
	if h := strings.TrimSpace(*hostFlag); h != "" {
		env.Host = h
	}
	if *portFlag >= 0 {
		if *portFlag > 65535 {
			log.Fatalf("invalid --port %d: must be between 0 and 65535", *portFlag)
		}
		env.Port = *portFlag
		env.PortExplicit = true
	}
	if d := strings.TrimSpace(*dataDirFlag); d != "" {
		env.DataDir = d
	}

	desktopMode := isDesktopBuild && !*headlessFlag

	bindPort := env.Port
	if desktopMode && !env.PortExplicit {
		bindPort = 0
	}
	listenAddr := net.JoinHostPort(env.Host, strconv.Itoa(bindPort))

	db, err := store.Open(filepath.Join(env.DataDir, "mm_helper.db"))
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}

	settingsStore := config.NewSettingsStore(env.DataDir)
	_ = settingsStore.Load()
	connStore := config.NewConnectionStore(env.DataDir)
	resolvedConn := connStore.Resolve(env)

	broadcaster := web.NewBroadcaster()
	manager := syncmgr.NewManager(
		env.DemoMode,
		resolvedConn,
		db,
		settingsStore,
		broadcaster.Publish,
	)

	router, _, err := web.NewRouter(web.RouterConfig{
		Env:         env,
		DB:          db,
		Settings:    settingsStore,
		Connections: connStore,
		Sync:        syncAdapter{m: manager},
		Broadcaster: broadcaster,
		DesktopMode: desktopMode,
	})
	if err != nil {
		_ = db.Close()
		log.Fatalf("failed to build HTTP router: %v", err)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		_ = db.Close()
		log.Fatalf("failed to listen on %s: %v", listenAddr, err)
	}

	actualPort := bindPort
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		actualPort = tcpAddr.Port
	}
	connectHost := env.Host
	if connectHost == "" || connectHost == "0.0.0.0" || connectHost == "::" {
		connectHost = "127.0.0.1"
	}
	serverURL := fmt.Sprintf("http://%s/", net.JoinHostPort(connectHost, strconv.Itoa(actualPort)))

	srv := &http.Server{
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	srvErrCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			srvErrCh <- serveErr
		}
		close(srvErrCh)
	}()

	appCtx, appCancel := context.WithCancel(context.Background())
	manager.Start(appCtx)

	var stopOnce sync.Once
	stopFn := func() {
		stopOnce.Do(func() {
			appCancel()
			broadcaster.Close()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
			manager.Stop()
			_ = db.Close()
		})
	}
	defer stopFn()

	if err := runUI(appCtx, serverURL, *headlessFlag, stopFn); err != nil {
		stopFn()
		log.Fatalf("application exited with error: %v", err)
	}

	select {
	case serveErr := <-srvErrCh:
		if serveErr != nil {
			log.Fatalf("http server error: %v", serveErr)
		}
	default:
	}
}

func waitForSignal(ctx context.Context, serverURL string, stopFn func()) error {
	log.Printf("Mattermost Helper listening on %s", serverURL)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case <-sigCh:
	case <-ctx.Done():
	}
	stopFn()
	return nil
}
