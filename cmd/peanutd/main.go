package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/peanut-hs/peanut/internal/api"
	"github.com/peanut-hs/peanut/internal/auth"
	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

func main() {
	// Hidden subcommand used by install.sh: hash the admin password
	// (read as one line on stdin) and print the stored form.
	if len(os.Args) > 1 && os.Args[1] == "admin-hash" {
		line, err := io.ReadAll(os.Stdin)
		if err != nil {
			log.Fatal(err)
		}
		h, err := auth.HashPassword(strings.TrimRight(string(line), "\r\n"))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(h)
		return
	}
	configPath := flag.String("config", "/etc/peanut/peanut.toml", "config file path")
	dev := flag.Bool("dev", false, "dev mode: data dir ./data, config ./peanut.toml")
	flag.Parse()

	if *dev {
		*configPath = "peanut.toml"
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *dev {
		cfg.DataDir = "data"
	}

	st, err := store.OpenWith(cfg.DataDir, cfg.SQLiteJournalMode)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer st.Close()

	srv := api.New(st, cfg)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Println("shutting down")
		os.Exit(0)
	}()

	if err := srv.Serve(); err != nil {
		fmt.Fprintln(os.Stderr, "serve:", err)
		os.Exit(1)
	}
}
