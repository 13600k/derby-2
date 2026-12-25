// Command derby2 is an inference router for agents.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/13600k/derby-2/internal/admin"
	"github.com/13600k/derby-2/internal/api"
	"github.com/13600k/derby-2/internal/dialect"
	"github.com/13600k/derby-2/internal/guard"
	"github.com/13600k/derby-2/internal/obs"
	"github.com/13600k/derby-2/internal/route"
	"github.com/13600k/derby-2/internal/session"
	"github.com/13600k/derby-2/internal/store"
	"github.com/13600k/derby-2/internal/upstream"
	"github.com/13600k/derby-2/web"
)

var version = "dev" // set when building

const usage = `derby2 is an inference router for agents.

  derby2                 run the router
  derby2 health          exit with 0 if it is running
  derby2 reset-admin     forget the admin password and print a new setup code
  derby2 export          print the settings, without credentials
  derby2 import FILE     replace the settings (stop the router first)
  derby2 version

Settings come from the environment:
  DERBY2_DATA            folder for the database         (/data)
  DERBY2_KEY_FILE        file with the master key        (/keys/master.key)
  DERBY2_AGENT_ADDR      address for agents              (:8420)
  DERBY2_ADMIN_ADDR      address for the web UI          (:8421)
  DERBY2_DRAIN           how long a shutdown waits for
                         replies that are still running  (10m)
`

func env(name, otherwise string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return otherwise
}

func open() (*store.Store, error) {
	key, err := store.MasterKey(env("DERBY2_KEY_FILE", "/keys/master.key"))
	if err != nil {
		return nil, fmt.Errorf("reading the master key: %w", err)
	}
	return store.Open(env("DERBY2_DATA", "/data"), key)
}

func main() {
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	var err error
	switch flag.Arg(0) {
	case "", "serve":
		err = serve()
	case "health":
		err = health()
	case "reset-admin":
		err = resetAdmin()
	case "export":
		err = export(os.Stdout)
	case "import":
		err = load(flag.Arg(1))
	case "version":
		fmt.Println(version)
	default:
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "derby2:", err)
		os.Exit(1)
	}
}

func health() error {
	_, port, err := net.SplitHostPort(env("DERBY2_AGENT_ADDR", ":8420"))
	if err != nil {
		return err
	}
	c := http.Client{Timeout: 3 * time.Second}
	res, err := c.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

func resetAdmin() error {
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	if err := admin.ResetAdmin(st); err != nil {
		return err
	}
	code, err := admin.SetupCode(st)
	if err != nil {
		return err
	}
	fmt.Println("The admin password is gone. Open the web UI and enter this setup code:", code)
	return nil
}

func export(w io.Writer) error {
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	b, err := admin.Export(st.Snapshot(), version)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func load(file string) error {
	if file == "" {
		return errors.New("name the file to import")
	}
	b, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return err
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()
	return admin.Import(st, "console", b)
}

func serve() error {
	drain, err := time.ParseDuration(env("DERBY2_DRAIN", "10m"))
	if err != nil {
		return fmt.Errorf("DERBY2_DRAIN: %w", err)
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Close()

	client := upstream.NewClient(version, st.Secret)
	engine := route.NewEngine(client, upstream.NewFetcher(), dialect.NewSealer(st.Box.Derive("reasoning")))
	engine.Settle = st.Settle
	engine.Cache.Most = func() int64 {
		gb := st.Snapshot().Settings.CacheGB
		if gb == 0 {
			gb = store.DefaultCacheGB
		}
		return int64(gb) << 30
	}
	agents := &api.Server{Store: st, Engine: engine, Index: session.NewIndex(), Recall: session.NewRecall(engine.Sealer), Limiter: guard.NewLimiter(), Recorder: obs.NewRecorder(st, version), Version: version}
	catalog := &admin.Catalog{Store: st, Client: client}
	ui := &admin.Server{Store: st, Agents: agents, Client: client, Catalog: catalog, Files: web.Files(), Version: version, Started: time.Now().UTC()}

	// What was learned before the last stop. Starting without it is fine.
	var saved route.Saved
	if err := st.LoadState("route", &saved); err != nil {
		slog.Warn("the saved routing state could not be read", "error", err)
	}
	engine.State.Import(saved)
	turns := agents.Index.Export()
	if err := st.LoadState("sessions", &turns); err != nil {
		slog.Warn("the saved sessions could not be read", "error", err)
	}
	agents.Index.Import(turns)
	if use, err := agents.Recorder.Use(); err != nil {
		slog.Warn("today's use of each key could not be read; limits count from now", "error", err)
	} else {
		for id, u := range use {
			agents.Limiter.Spend(id, "", u.Cost, u.Tokens)
		}
	}
	agents.Resume()
	st.OnChange(agents.Enforce)

	a, err := net.Listen("tcp", env("DERBY2_AGENT_ADDR", ":8420"))
	if err != nil {
		return err
	}
	b, err := net.Listen("tcp", env("DERBY2_ADMIN_ADDR", ":8421"))
	if err != nil {
		return err
	}
	code, err := admin.SetupCode(st)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	back, halt := context.WithCancel(context.Background()) // background work outlives the last reply
	defer halt()
	go agents.Recorder.Run(back)
	go agents.Follow(back)
	go engine.Watch(back, st.Snapshot, time.Second)
	go catalog.Run(back)
	save := func() {
		if err := errors.Join(st.SaveState("route", engine.State.Export()), st.SaveState("sessions", agents.Index.Export())); err != nil {
			slog.Error("the routing state could not be saved", "error", err)
		}
	}
	go func() {
		tick := time.NewTicker(20 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-back.Done():
				return
			case <-tick.C:
				save()
				agents.Enforce(st.Snapshot()) // keys can expire while a reply runs
			}
		}
	}()

	server := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10,
			ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug)}
	}
	sa, sb := server(agents.Handler()), server(ui.Handler())
	failed := make(chan error, 2)
	go func() { failed <- sa.Serve(a) }()
	go func() { failed <- sb.Serve(b) }()
	slog.Info("derby2 is running", "version", version, "agents", a.Addr().String(), "admin", b.Addr().String())
	if code != "" {
		slog.Info("no admin password is set yet; open the web UI and enter the setup code", "code", code)
	}

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	stop() // a second signal ends it at once
	slog.Info("stopping; waiting for replies that are still running", "at_most", drain)
	wait, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	left := make(chan bool, 1)
	go func() { left <- agents.Leave(wait) }() // conversations, which Shutdown doesn't know of
	if err := sa.Shutdown(wait); !<-left || err != nil {
		agents.StopAll()
		last, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sa.Shutdown(last)
		agents.Leave(last)
	}
	_ = sb.Close()
	halt()
	agents.Recorder.Wait()
	save()
	return nil
}
