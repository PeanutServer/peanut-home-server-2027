package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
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
	drives := make([]store.Drive, 0, len(cfg.PoolDrives))
	for _, d := range cfg.PoolDrives {
		drives = append(drives, store.Drive{Path: d.Path, LimitGB: d.LimitGB})
	}
	st, err := store.OpenWithDrives(cfg.DataDir, drives, cfg.SQLiteJournalMode)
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
	// The nudge: one backup-nudge frame for a named nut on the beacon
	// channel. The schedule monitor uses it for lapsing nuts (DESIGN
	// D7); the dashboard's "start backup" button uses it via
	// srv.SetNudge for an immediate backup. Send opens its own socket,
	// so this works even when the presence beacon is switched off.
	nudge := func(nut, nonce string) {
		log.Printf("beacon: nudging nut %q to run its backup (nonce %s)", nut, nonce)
		_ = beacon.Send(beacon.BackupFrame(cfg.ShellName, cfg.ShellNumber, nut, nonce, apiPort), beacon.BroadcastAddrs())
	}
	srv.SetNudge(nudge)

	if cfg.Beacon {
		beacon.Start(func() string { return cfg.ShellName }, func() int { return cfg.ShellNumber },
			apiPort, beacon.Interval, beaconStop)
		log.Printf("beacon: advertising every %s on udp/%d", beacon.Interval, beacon.Port)

		// Backup fallback monitor (DESIGN D7): the nut's own OS
		// scheduler is primary; this nudges any nut that lapses its
		// declared backup window, over the same beacon channel. The
		// Shell name is read live so the wizard's rename propagates.
		go schedule.Run(st, nudge, 30*time.Second, time.Now, beaconStop)
		log.Println("schedule: nudging nuts that lapse a backup window (D7 fallback)")
	}

	// Plain-HTTP companion listener: bounces http://traffic to the
	// TLS dashboard so typing the server address works. Best effort -
	// binding :80 as an unprivileged user needs capability help (the
	// installer grants it); a failure here is logged, never fatal.
	// The redirect only makes sense while the dashboard speaks TLS: in
	// HTTP mode (the default) Serve() serves redirect_addr directly.
	tlsOn := cfg.TLS != nil && *cfg.TLS
	if cfg.RedirectAddr != "" && tlsOn {
		go func() {
			ln, err := net.Listen("tcp", cfg.RedirectAddr)
			if err != nil {
				log.Printf("redirect: %s unavailable (%v) - dashboard stays on https://:%d", cfg.RedirectAddr, err, apiPort)
				return
			}
			log.Printf("redirect: http://%s -> https://...:%d", cfg.RedirectAddr, apiPort)
			_ = (&http.Server{Handler: api.RedirectHandler(apiPort), ReadHeaderTimeout: 5 * time.Second}).Serve(ln)
		}()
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
