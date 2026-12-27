package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"notes/internal/embed"
	"notes/internal/garden"
	"notes/internal/httpapi"
	"notes/internal/store"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "notesd:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "serve":
		return serve()
	case "token":
		return tokenCmd(args[1:])
	case "backup":
		return backupCmd(args[1:])
	case "healthcheck":
		return healthcheck()
	case "embed":
		return embedBackfill()
	case "garden":
		return gardenCmd(args[1:])
	case "version":
		fmt.Println("notesd 0.1.0")
		return nil
	case "-h", "--help", "help":
		fmt.Println(`notesd — personal memory for agents

  notesd serve                                  run the server
  notesd token add <name> [--host H] [--project P] [--scope read|write]
  notesd token list
  notesd token revoke <name>
  notesd embed                                  backfill embeddings now
  notesd garden [--dry-run] [--limit N]         distill inbox captures once
  notesd garden --stats [--days N]              gardener counters and recent errors
  notesd backup                                 VACUUM INTO $NOTES_BACKUP_DIR
  notesd backup verify <file>                   check a dump read-only
  notesd healthcheck                            probe /healthz (for Docker)
  notesd version

Env: NOTES_ADDR :8080 · NOTES_DB /data/notes.db · NOTES_BACKUP_DIR /backup
     NOTES_BACKUP_EVERY 1h · NOTES_BACKUP_KEEP 48
     NOTES_OPENCODE_KEY / _FILE · NOTES_GARDEN_MODEL deepseek-v4.1-flash
     NOTES_GARDEN_EVERY 24h · NOTES_GARDEN_BATCH 20 · NOTES_GARDEN_RETRY 30m`)
		return nil
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// backupCmd creates a dump, or verifies an existing one read-only.
func backupCmd(args []string) error {
	if len(args) > 0 && args[0] == "verify" {
		if len(args) != 2 {
			return errors.New("usage: notesd backup verify <file>")
		}
		rep, err := store.Verify(args[1])
		if err != nil {
			return err
		}
		fmt.Printf("%s\nversion=%d records=%d blocks=%d integrity=%s\n",
			rep.Path, rep.Version, rep.Records, rep.Blocks, rep.Integrity)
		return nil
	}
	if len(args) != 0 {
		return errors.New("usage: notesd backup [verify <file>]")
	}
	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()
	path, err := st.Backup(env("NOTES_BACKUP_DIR", "/backup"), envInt("NOTES_BACKUP_KEEP", 48))
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

func openStore() (*store.Store, error) {
	st, err := store.Open(env("NOTES_DB", "/data/notes.db"))
	if err != nil {
		return nil, err
	}
	st.SetSecretPolicy(env("NOTES_SECRETS", "allow"))
	return st, nil
}

// healthcheck is a binary subcommand because the runtime image has no shell,
// no curl, and no wget.
func healthcheck() error {
	addr := env("NOTES_ADDR", ":8080")
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 2 * time.Second}
	res, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s", res.Status)
	}
	return nil
}

func serve() error {
	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if enabled, err := setupEmbedder(st, log); err != nil {
		return err
	} else if !enabled {
		log.Info("embeddings disabled: NOTES_OPENROUTER_KEY not set")
	}
	srv := httpapi.New(st, log)
	addr := env("NOTES_ADDR", ":8080")
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Info("listening", "addr", addr, "db", env("NOTES_DB", "/data/notes.db"))

	gardener, gardenOn, err := setupGarden(st, log)
	if err != nil {
		return err
	}
	if !gardenOn {
		log.Info("gardener disabled: NOTES_OPENCODE_KEY not set")
	}

	stop := make(chan struct{})
	go backupLoop(st, log, stop)
	go embedLoop(st, log, stop)
	if gardener != nil {
		go gardenLoop(gardener, log, stop)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-sig:
		log.Info("shutting down")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}
	close(stop)
	return nil
}

// backupLoop is the only writer of dumps; restic on the host picks them up.
// A failed backup must not kill the server, but must be visible.
func backupLoop(st *store.Store, log *slog.Logger, stop <-chan struct{}) {
	every, err := time.ParseDuration(env("NOTES_BACKUP_EVERY", "1h"))
	if err != nil || every <= 0 {
		every = time.Hour
	}
	dir := env("NOTES_BACKUP_DIR", "")
	if dir == "" {
		return
	}
	keep := envInt("NOTES_BACKUP_KEEP", 48)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			path, err := st.Backup(dir, keep)
			if err != nil {
				log.Error("backup failed", "err", err)
				continue
			}
			log.Info("backup", "path", path)
		case <-stop:
			return
		}
	}
}

// setupEmbedder enables the vector channel only when a key is present. A
// missing key is not an error: subject + FTS must keep working forever.
func setupEmbedder(st *store.Store, log *slog.Logger) (bool, error) {
	key := env("NOTES_OPENROUTER_KEY", "")
	if key == "" {
		if path := env("NOTES_OPENROUTER_KEY_FILE", ""); path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				return false, err
			}
			key = strings.TrimSpace(string(b))
		}
	}
	if key == "" {
		return false, nil
	}
	model := env("NOTES_EMBED_MODEL", "openai/text-embedding-3-small")
	c := embed.New(env("NOTES_EMBED_URL", "https://openrouter.ai/api/v1/embeddings"), key, model, envInt("NOTES_EMBED_DIM", 1536))
	st.SetEmbedder(c)
	if log != nil {
		log.Info("embeddings enabled", "model", model, "dim", c.Dim())
	}
	return true, nil
}

func embedBackfill() error {
	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ok, err := setupEmbedder(st, log)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("NOTES_OPENROUTER_KEY / NOTES_OPENROUTER_KEY_FILE is not set")
	}
	for {
		n, tokens, err := st.EmbedPending(context.Background(), 32)
		if err != nil {
			return err
		}
		if n == 0 {
			fmt.Println("done")
			return nil
		}
		fmt.Printf("embed %d blocks, %d tokens\n", n, tokens)
	}
}

// setupGarden enables the daily inbox gardener only when an OpenCode API key
// is present. A missing key is not an error: dumps keep accumulating in the
// inbox until the key is added.
func setupGarden(st *store.Store, log *slog.Logger) (*garden.Runner, bool, error) {
	key := env("NOTES_OPENCODE_KEY", "")
	if key == "" {
		if path := env("NOTES_OPENCODE_KEY_FILE", ""); path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, false, err
			}
			key = strings.TrimSpace(string(b))
		}
	}
	if strings.TrimSpace(key) == "" {
		return nil, false, nil
	}
	url := env("NOTES_GARDEN_URL", garden.DefaultURL)
	model := env("NOTES_GARDEN_MODEL", garden.DefaultModel)
	c := garden.NewClient(url, key, model)
	if log != nil {
		log.Info("gardener enabled", "model", c.Model(), "url", c.URL(),
			"every", env("NOTES_GARDEN_EVERY", "24h"))
	}
	return garden.NewRunner(st, c, log), true, nil
}

// gardenCmd is the one-shot form: it shares the same runner as the background
// loop, so a dry run shows exactly what the loop would have done.
func gardenCmd(args []string) error {
	dryRun := false
	stats := false
	days := 7
	limit := envInt("NOTES_GARDEN_BATCH", 20)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dry-run":
			dryRun = true
		case "--stats":
			stats = true
		case "--days":
			i++
			if i >= len(args) {
				return errors.New("--days needs a number")
			}
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return fmt.Errorf("bad --days %q", args[i])
			}
			days = n
		case "--limit":
			i++
			if i >= len(args) {
				return errors.New("--limit needs a number")
			}
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return fmt.Errorf("bad --limit %q", args[i])
			}
			limit = n
		default:
			return fmt.Errorf("unknown garden flag %q", args[i])
		}
	}
	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()
	if stats {
		out, err := st.GardenStatsText(days)
		if err != nil {
			return err
		}
		fmt.Println(out)
		return nil
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	runner, ok, err := setupGarden(st, log)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("NOTES_OPENCODE_KEY / NOTES_OPENCODE_KEY_FILE is not set")
	}
	res, err := runner.RunOnce(context.Background(), garden.Options{Limit: limit, DryRun: dryRun})
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
	return err
}

// gardenLoop runs the gardener once at startup (no-op on an empty inbox) and
// then once per NOTES_GARDEN_EVERY. A provider failure is retried sooner than
// a full day, with the same cap, so one transient 5xx does not lose a day.
func gardenLoop(r *garden.Runner, log *slog.Logger, stop <-chan struct{}) {
	every, err := time.ParseDuration(env("NOTES_GARDEN_EVERY", "24h"))
	if err != nil || every <= 0 {
		every = 24 * time.Hour
	}
	retry, err := time.ParseDuration(env("NOTES_GARDEN_RETRY", "30m"))
	if err != nil || retry <= 0 || retry > every {
		retry = 30 * time.Minute
		if retry > every {
			retry = every
		}
	}
	delay := time.Duration(0)
	for {
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-stop:
				t.Stop()
				return
			}
		}
		res, err := r.RunOnce(context.Background(), garden.Options{Limit: envInt("NOTES_GARDEN_BATCH", 20)})
		if err != nil {
			log.Error("gardener run failed", "err", err)
			delay = retry
			continue
		}
		if res.Processed > 0 {
			log.Info("gardener run", "processed", res.Processed, "distilled", res.Distilled,
				"failed", res.Failed, "tokens", res.Tokens)
		}
		delay = every
	}
}

// embedLoop fills vectors in the background. A failure (expired key, provider
// down) is logged once per attempt and retried; recall degrades to FTS.
func embedLoop(st *store.Store, log *slog.Logger, stop <-chan struct{}) {
	every, err := time.ParseDuration(env("NOTES_EMBED_EVERY", "20s"))
	if err != nil || every <= 0 {
		every = 20 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	failures := 0
	for {
		select {
		case <-t.C:
			n, tokens, err := st.EmbedPending(context.Background(), envInt("NOTES_EMBED_BATCH", 32))
			if err != nil {
				failures++
				if failures == 1 || failures%10 == 0 {
					log.Error("embedding", "err", err, "failures", failures)
				}
				continue
			}
			if n > 0 {
				failures = 0
				log.Info("embedded", "blocks", n, "tokens", tokens)
			}
		case <-stop:
			return
		}
	}
}

func tokenCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: notesd token add|list|revoke")
	}
	st, err := openStore()
	if err != nil {
		return err
	}
	defer st.Close()

	switch args[0] {
	case "add":
		name, host, project, scope := "", "", "", "write"
		rest := args[1:]
		positional := []string{}
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case "--host":
				i++
				if i < len(rest) {
					host = rest[i]
				}
			case "--project":
				i++
				if i < len(rest) {
					project = rest[i]
				}
			case "--scope":
				i++
				if i < len(rest) {
					scope = rest[i]
				}
			default:
				positional = append(positional, rest[i])
			}
		}
		if len(positional) != 1 {
			return errors.New("usage: notesd token add <name> [--host H] [--project P] [--scope read|write]")
		}
		name = positional[0]
		token, err := st.AddClient(name, host, project, scope)
		if err != nil {
			return err
		}
		fmt.Printf("client %s (%s)\ntoken (shown once): %s\n", name, scope, token)
		return nil

	case "list":
		clients, err := st.Clients()
		if err != nil {
			return err
		}
		for _, c := range clients {
			fmt.Printf("%-24s %-5s host=%-12s project=%s\n", c.ID, c.Scope, c.Host, c.DefaultProject)
		}
		return nil

	case "revoke":
		if len(args) != 2 {
			return errors.New("usage: notesd token revoke <name>")
		}
		return st.RevokeClient(args[1])
	}
	return fmt.Errorf("unknown token command %q", args[0])
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}
