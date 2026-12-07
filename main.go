package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func envDefault(key, fallback string) string {
	if s := os.Getenv(key); s != "" {
		return s
	}
	return fallback
}

func main() {
	// Databases and snapshots contain private reports and credential hashes.
	syscall.Umask(0o077)
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		args = []string{"serve"}
	}
	addr := envDefault("GALLERY_ADDR", ":8080")
	if args[0] == "healthcheck" && len(args) == 1 {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return err
		}
		switch host {
		case "", "0.0.0.0":
			host = "127.0.0.1"
		case "::":
			host = "::1"
		}
		client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
		resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/readyz")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 204 {
			return fmt.Errorf("not ready: %s", resp.Status)
		}
		return nil
	}
	if !(len(args) == 1 && (args[0] == "serve" || args[0] == "reports") || len(args) == 2 && (args[0] == "backup" || (args[0] == "remove" || args[0] == "review") && validID(args[1]))) {
		return errors.New("usage: gallery [serve | healthcheck | reports | review <toy-uuid> | remove <toy-uuid> | backup <new-file>]")
	}
	var moderator *telegramModerator
	if args[0] == "serve" {
		var err error
		if moderator, err = configuredModerator(); err != nil {
			return err
		}
	}
	path := envDefault("GALLERY_DB", "/data/gallery.db")
	// Never let an operator typo silently open an empty moderation database.
	if args[0] != "serve" {
		if _, err := os.Stat(path); err != nil {
			return err
		}
	}
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	switch args[0] {
	case "review":
		return requestReview(context.Background(), db, args[1])
	case "reports":
		return listReports(db, os.Stdout)
	case "remove":
		res, err := db.Exec("DELETE FROM toys WHERE id=?", args[1])
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("toy not found")
		}
		return nil
	case "backup":
		return backup(db, args[1])
	}
	a := &app{db: db, captchaSecret: os.Getenv("TURNSTILE_SECRET")}
	s := &http.Server{Addr: addr, Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if moderator != nil {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			moderator.run(ctx, db)
		}()
		defer func() { cancel(); <-stopped }()
	} else {
		log.Print("Telegram moderation not configured: submissions remain private until reviewed")
	}
	log.Printf("gallery listening on %s", listener.Addr())
	done := make(chan error, 1)
	go func() { done <- s.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return s.Shutdown(shutdown)
	}
}

// A streaming JSON object per report. No public admin API or admin token.
func listReports(db *sql.DB, out io.Writer) error {
	rows, err := db.Query(`SELECT r.toy_id,t.title,r.reporter_id,r.reason,r.created_at FROM reports r JOIN toys t ON t.id=r.toy_id ORDER BY r.created_at,r.toy_id,r.reporter_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	enc := json.NewEncoder(out)
	for rows.Next() {
		var id, title, reporter, reason string
		var created int64
		if err := rows.Scan(&id, &title, &reporter, &reason, &created); err != nil {
			return err
		}
		if err := enc.Encode(map[string]any{"toy_id": id, "title": title, "reporter_id": reporter, "reason": reason, "created_at": time.Unix(created, 0).UTC()}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func backup(db *sql.DB, path string) error {
	dest, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// SQLite accepts an empty output file. Reserve it exclusively so an existing backup is never overwritten.
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err == nil {
		_, err = db.Exec("VACUUM INTO ?", dest)
	}
	if err != nil {
		_ = os.Remove(dest)
	}
	return err
}
