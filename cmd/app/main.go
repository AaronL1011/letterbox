// Command app runs Letterbox (or its single-binary maintenance subcommands:
// backup, restore, gc). Its modules are listed in internal/app.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // every time zone loads, whatever the host has (about 450 KB)

	"github.com/aaronl1011/letterbox/internal/app"
	"github.com/aaronl1011/letterbox/internal/mail/storage"
	"github.com/aaronl1011/letterbox/internal/platform/kernel"
	"github.com/aaronl1011/letterbox/internal/platform/secrets"
)

func main() {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "backup", "restore", "gc":
			if err := runAdmin(os.Args[1], os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "letterbox %s: %v\n", os.Args[1], err)
				os.Exit(1)
			}
			return
		}
	}
	kernel.Main(app.Modules()...)
}

func runAdmin(cmd string, args []string) error {
	dataDir := envOr("APP_DATA_DIR", "./data")
	prod := strings.EqualFold(envOr("APP_ENV", "dev"), "prod")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	switch cmd {
	case "backup":
		if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
			return fmt.Errorf("usage: letterbox backup <dest-dir>")
		}
		key, err := secrets.KeyFromEnv(envOr, dataDir, prod)
		if err != nil {
			return err
		}
		st, err := storage.Open(ctx, dataDir, key)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		m, err := st.BackupTo(ctx, args[0])
		if err != nil {
			return err
		}
		out, _ := json.MarshalIndent(m, "", "  ")
		fmt.Println(string(out))
		return nil

	case "restore":
		if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
			return fmt.Errorf("usage: letterbox restore <backup-dir>")
		}
		if err := storage.RestoreFrom(args[0], dataDir); err != nil {
			return err
		}
		fmt.Printf("restored %s -> %s (mailcache.db cleared for clean rebuild)\n", args[0], dataDir)
		return nil

	case "gc":
		minAge := 15 * time.Minute
		if len(args) == 1 && args[0] == "--now" {
			minAge = 0
		}
		key, err := secrets.KeyFromEnv(envOr, dataDir, prod)
		if err != nil {
			return err
		}
		st, err := storage.Open(ctx, dataDir, key)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		rep, err := st.CollectGarbageBlobs(ctx, minAge)
		if err != nil {
			return err
		}
		out, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(out))
		return nil
	}
	return nil
}

func envOr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}
