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
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"mattermost-helper/internal/applog"
	"mattermost-helper/internal/config"
	"mattermost-helper/internal/store"
	syncmgr "mattermost-helper/internal/sync"
	"mattermost-helper/internal/web"
)

var (
	// Injected at build time via -ldflags "-X main.buildVersion=... -X main.buildTime=...".
	buildVersion = ""
	buildTime    = ""
)

func resolveBuildInfo(rawVersion, rawTime string) (version, commit, builtAt string) {
	commit = strings.TrimSpace(rawVersion)
	builtAt = strings.TrimSpace(rawTime)

	if commit == "" || builtAt == "" {
		if info, ok := debug.ReadBuildInfo(); ok && info != nil {
			var vcsRev, vcsTime string
			var vcsDirty bool
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					vcsRev = strings.TrimSpace(s.Value)
				case "vcs.time":
					vcsTime = strings.TrimSpace(s.Value)
				case "vcs.modified":
					vcsDirty = s.Value == "true"
				}
			}
			if commit == "" && vcsRev != "" {
				if len(vcsRev) > 7 {
					vcsRev = vcsRev[:7]
				}
				if vcsDirty {
					vcsRev += "-dirty"
				}
				commit = vcsRev
			}
			if builtAt == "" && vcsTime != "" {
				builtAt = vcsTime
			}
		}
	}

	if ts, err := time.Parse(time.RFC3339, builtAt); err == nil {
		builtAt = ts.UTC().Format(time.RFC3339)
		stamp := ts.Local().Format("2006.01.02-15:04")
		if commit != "" && commit != "dev" {
			version = fmt.Sprintf("v%s (%s)", stamp, commit)
		} else {
			version = "v" + stamp
		}
		return version, commit, builtAt
	}

	if commit != "" {
		return commit, commit, builtAt
	}
	return "dev", "", builtAt
}

type trayCallbacks struct {
	OnShow func()
	OnSync func()
	OnQuit func()
}

type trayController interface {
	Enabled() bool
	IsQuiet() bool
	Start()
	Update(lang string, replyCount, vipCount int)
	Stop()
}

type desktopNotifier interface {
	Start()
	Notify(title, body string)
	Close()
}

type reusableWindowOpener interface {
	Open(rawURL string) error
	ForceClose() error
	IsOpen() bool
	Close()
}

type desktopBridge struct {
	mu      sync.RWMutex
	onShow  func()
	isQuiet func() bool
}

func (b *desktopBridge) SetHooks(onShow func(), isQuiet func() bool) {
	b.mu.Lock()
	b.onShow = onShow
	b.isQuiet = isQuiet
	b.mu.Unlock()
}

func (b *desktopBridge) Show() {
	b.mu.RLock()
	fn := b.onShow
	b.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (b *desktopBridge) IsQuiet() bool {
	b.mu.RLock()
	fn := b.isQuiet
	b.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return false
}

type uiOptions struct {
	Ctx             context.Context
	ServerURL       string
	Headless        bool
	Broadcaster     *web.Broadcaster
	FetchTray       func() (lang string, replyCount int, vipCount int)
	SyncNow         func()
	StopFn          func()
	SetDesktopHooks func(onShow func(), isQuiet func() bool)
}

type syncAdapter struct {
	m *syncmgr.Manager
}

func (a syncAdapter) SyncNow(ctx context.Context) (any, error) {
	return a.m.SyncNow(ctx), nil
}

func (a syncAdapter) Backfill(ctx context.Context, hours int) (any, error) {
	res, err := a.m.Backfill(ctx, hours)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (a syncAdapter) Reload(conn config.ResolvedConnection) {
	a.m.Reload(conn)
}

func (a syncAdapter) Status() any {
	return a.m.Status()
}

func (a syncAdapter) ReplyToItem(ctx context.Context, unitKey, text string) (*web.ReplyResult, error) {
	res, err := a.m.ReplyToItem(ctx, unitKey, text)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.ReplyResult{
		Item:          res.Item,
		PostID:        res.PostID,
		MatchedAction: res.MatchedAction,
		MatchedToken:  res.MatchedToken,
	}, nil
}

func (a syncAdapter) LoadFullThread(ctx context.Context, unitKey string) ([]store.Message, error) {
	return a.m.LoadFullThread(ctx, unitKey)
}

func (a syncAdapter) LoadContext(ctx context.Context, unitKey, mode string) (*web.ContextResult, error) {
	res, err := a.m.LoadContext(ctx, unitKey, mode)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.ContextResult{
		Messages:    res.Messages,
		Mode:        res.Mode,
		FocalPostID: res.FocalPostID,
		Count:       res.Count,
	}, nil
}

func (a syncAdapter) ToggleReaction(ctx context.Context, unitKey, postID, emojiName string, add bool) (*web.ReactionResult, error) {
	res, err := a.m.ToggleReaction(ctx, unitKey, postID, emojiName, add)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.ReactionResult{
		Item:          res.Item,
		PostID:        res.PostID,
		EmojiName:     res.EmojiName,
		Added:         res.Added,
		Reactions:     res.Reactions,
		MatchedAction: res.MatchedAction,
		MatchedToken:  res.MatchedToken,
	}, nil
}

func (a syncAdapter) ProxyFile(ctx context.Context, fileID string, thumbnail bool) (*web.FileStream, error) {
	res, err := a.m.ProxyFile(ctx, fileID, thumbnail)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return &web.FileStream{
		Body:        res.Body,
		ContentType: res.ContentType,
		Filename:    res.Filename,
		Size:        res.Size,
	}, nil
}

func main() {
	demoFlag := flag.Bool("demo", false, "run with realistic sample data and zero Mattermost network calls")
	hostFlag := flag.String("host", "", "bind host (overrides MM_HOST, default 127.0.0.1)")
	portFlag := flag.Int("port", -1, "bind port (overrides MM_PORT, default 8787; 0 for ephemeral)")
	dataDirFlag := flag.String("data-dir", "", "data directory (overrides MM_DATA_DIR)")
	headlessFlag := flag.Bool("headless", false, "run HTTP server without opening a desktop window")
	flag.Parse()

	dotEnvErr := config.LoadDotEnv()
	env := config.LoadEnv()

	if *demoFlag {
		env.DemoMode = true
	}
	if h := strings.TrimSpace(*hostFlag); h != "" {
		env.Host = h
	}
	if *portFlag >= 0 {
		if *portFlag > 65535 {
			log.Fatalf("[FATAL] invalid --port %d: must be between 0 and 65535", *portFlag)
		}
		env.Port = *portFlag
		env.PortExplicit = true
	}
	if d := strings.TrimSpace(*dataDirFlag); d != "" {
		env.DataDir = d
	}

	appLogger, logErr := applog.Init(env.DataDir)
	if logErr != nil {
		log.Printf("[WARN] failed to initialize error log in %s: %v", env.DataDir, logErr)
	} else {
		log.SetOutput(appLogger.StdLogWriter())
		defer func() { _ = appLogger.Close() }()
		defer func() {
			if r := recover(); r != nil {
				appLogger.LogPanic(r, debug.Stack())
				_ = appLogger.Close()
				panic(r)
			}
		}()
	}

	if dotEnvErr != nil {
		log.Printf("[WARN] failed to load .env: %v", dotEnvErr)
	}

	desktopMode := isDesktopBuild && !*headlessFlag

	bindPort := env.Port
	if desktopMode && !env.PortExplicit {
		bindPort = 0
	}
	listenAddr := net.JoinHostPort(env.Host, strconv.Itoa(bindPort))

	db, err := store.Open(filepath.Join(env.DataDir, "mm_helper.db"))
	if err != nil {
		log.Fatalf("[FATAL] failed to open database: %v", err)
	}

	settingsStore := config.NewSettingsStore(env.DataDir)
	_ = settingsStore.Load()
	connStore := config.NewConnectionStore(env.DataDir)
	resolvedConn := connStore.Resolve(env)

	bridge := &desktopBridge{}
	notifier := newDesktopNotifier(bridge.Show)
	if desktopMode {
		notifier.Start()
	}
	notifyThrottle := NewNotificationThrottle(5*time.Second, 1500*time.Millisecond)
	broadcaster := web.NewBroadcaster()
	mmWindow := newReusableWindowOpener(env.DataDir, func(open bool) {
		broadcaster.Publish(map[string]any{
			"type":        "window",
			"window_open": open,
		})
	})
	var (
		openWindowFn  func(string) error
		closeWindowFn func() error
		windowOpenFn  func() bool
	)
	if desktopMode {
		openWindowFn = mmWindow.Open
		closeWindowFn = mmWindow.ForceClose
		windowOpenFn = mmWindow.IsOpen
	}

	manager := syncmgr.NewManager(
		env.DemoMode,
		resolvedConn,
		db,
		settingsStore,
		broadcaster.Publish,
		syncmgr.WithNotificationHandler(func(ev syncmgr.NotificationEvent) {
			if !desktopMode || bridge.IsQuiet() {
				return
			}
			cfg := settingsStore.Load()
			if !cfg.NotificationsEnabled {
				return
			}
			if !notifyThrottle.Allow(ev.UnitKey) {
				return
			}
			title, body := FormatNotification(cfg.Language, ev)
			notifier.Notify(title, body)
		}),
	)

	appVersion, appCommit, appBuildTime := resolveBuildInfo(buildVersion, buildTime)

	router, _, err := web.NewRouter(web.RouterConfig{
		Env:         env,
		DB:          db,
		Settings:    settingsStore,
		Connections: connStore,
		Sync:        syncAdapter{m: manager},
		Broadcaster: broadcaster,
		DesktopMode: desktopMode,
		Version:     appVersion,
		BuildTime:   appBuildTime,
		BuildCommit: appCommit,
		OpenWindow:  openWindowFn,
		CloseWindow: closeWindowFn,
		WindowOpen:  windowOpenFn,
	})
	if err != nil {
		mmWindow.Close()
		notifier.Close()
		_ = db.Close()
		log.Fatalf("[FATAL] failed to build HTTP router: %v", err)
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		mmWindow.Close()
		notifier.Close()
		_ = db.Close()
		log.Fatalf("[FATAL] failed to listen on %s: %v", listenAddr, err)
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

	var (
		stopOnce sync.Once
		trayWG   sync.WaitGroup
	)
	stopFn := func() {
		stopOnce.Do(func() {
			appCancel()
			mmWindow.Close()
			notifier.Close()
			broadcaster.Close()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
			trayWG.Wait()
			manager.Stop()
			_ = db.Close()
		})
	}
	defer stopFn()

	fetchTray := func() (string, int, int) {
		if appCtx.Err() != nil {
			return "", 0, 0
		}
		lang := settingsStore.Load().Language
		replyCount, vipCount, countErr := db.CountReplyAndVIP()
		if countErr != nil {
			return lang, 0, 0
		}
		return lang, replyCount, vipCount
	}

	var traySyncing atomic.Bool
	triggerTraySync := func() {
		if appCtx.Err() != nil {
			return
		}
		if !traySyncing.CompareAndSwap(false, true) {
			return
		}
		trayWG.Add(1)
		go func() {
			defer trayWG.Done()
			defer traySyncing.Store(false)
			syncCtx, cancel := context.WithTimeout(appCtx, 60*time.Second)
			defer cancel()
			_ = manager.SyncNow(syncCtx)
			broadcaster.Publish(map[string]any{
				"type":   "refresh",
				"reason": "tray_sync",
				"sync":   manager.Status(),
			})
		}()
	}

	if err := runUI(uiOptions{
		Ctx:             appCtx,
		ServerURL:       serverURL,
		Headless:        *headlessFlag,
		Broadcaster:     broadcaster,
		FetchTray:       fetchTray,
		SyncNow:         triggerTraySync,
		StopFn:          stopFn,
		SetDesktopHooks: bridge.SetHooks,
	}); err != nil {
		stopFn()
		log.Fatalf("[FATAL] application exited with error: %v", err)
	}

	select {
	case serveErr := <-srvErrCh:
		if serveErr != nil {
			log.Fatalf("[FATAL] http server error: %v", serveErr)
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
