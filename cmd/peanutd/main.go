package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/peanut-hs/peanut/internal/api"
	"github.com/peanut-hs/peanut/internal/auth"
	"github.com/peanut-hs/peanut/internal/beacon"
	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/schedule"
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

	// The pool comes from the config; before the wizard runs it is
	// blank and the store falls back to the data dir (D3).
	st, err := store.OpenWith(cfg.DataDir, cfg.Pool, cfg.SQLiteJournalMode)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer st.Close()

	// The privileged helper (poolctl) lives outside the data dir:
	// install.sh puts it in /opt/peanut (config: helper_path).
	srv := api.New(st, cfg, *configPath, cfg.HelperPath)

	// LAN presence beacon: client installs listen for this for a
	// moment before falling back to the subnet scan (config: beacon).
	// The name is read live so the setup wizard's rename propagates
	// on the next frame.
	beaconStop := make(chan struct{})
	apiPort := 9465
	if _, p, err := net.SplitHostPort(cfg.Listen); err == nil {
		if n, err := strconv.Atoi(p); err == nil {
			apiPort = n
		}
	}
	if cfg.Beacon {
		beacon.Start(func() string { return cfg.ShellName }, apiPort, beacon.Interval, beaconStop)
		log.Printf("beacon: advertising every %s on udp/%d", beacon.Interval, beacon.Port)

		// Backup fallback monitor (DESIGN D7): the nut's own OS
		// scheduler is primary; this nudges any nut that lapses its
		// declared backup window, over the same beacon channel. The
		// Shell name is read live so the wizard's rename propagates.
		go schedule.Run(st, func(nut, nonce string) {
			log.Printf("schedule: nudging nut %q to run its backup (nonce %s)", nut, nonce)
			_ = beacon.Send(beacon.BackupFrame(cfg.ShellName, nut, nonce, apiPort), beacon.BroadcastAddrs())
		}, 30*time.Second, time.Now, beaconStop)
		log.Println("schedule: nudging nuts that lapse a backup window (D7 fallback)")
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Println("shutting down")
		close(beaconStop)
		os.Exit(0)
	}()

	if err := srv.Serve(); err != nil {
		fmt.Fprintln(os.Stderr, "serve:", err)
		os.Exit(1)
	}
}
