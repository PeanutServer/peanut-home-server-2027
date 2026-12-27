package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	server := fs.String("server", "https://127.0.0.1:9465", "peanutd endpoint")
	ca := fs.String("ca", "", "CA cert for pinning (empty = system roots)")
	insecure := fs.Bool("insecure", false, "skip TLS verification (dev)")
	fs.Parse(reorderFlags(os.Args[2:]))

	client := newClient(*server, *ca, *insecure)

	switch cmd {
	case "status":
		out, err := doGet(client, *server, "/api/status")
		if err != nil {
			fatal(err)
		}
		fmt.Println(out)
	case "health":
		out, err := doGet(client, *server, "/api/health")
		if err != nil {
			fatal(err)
		}
		fmt.Println(out)
	case "machines":
		out, err := doGet(client, *server, "/api/machines")
		if err != nil {
			fatal(err)
		}
		fmt.Println(out)
	case "enroll":
		if fs.NArg() < 1 {
			fmt.Fprintln(os.Stderr, "usage: peanut enroll <machine-name>")
			os.Exit(2)
		}
		machine := fs.Arg(0)
		body, _ := json.Marshal(map[string]string{"name": machine, "os": osName()})
		resp, err := client.Post(*server+"/api/machines/enroll", "application/json", strings.NewReader(string(body)))
		if err != nil {
			fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		fmt.Println(strings.TrimSpace(string(b)))
		if resp.StatusCode != 200 {
			fatal(fmt.Errorf("HTTP %d", resp.StatusCode))
		}
	case "version":
		fmt.Println("peanut 0.1.0")
	case "help", "--help", "-h":
		usage()
	default:
		fmt.Fprintln(os.Stderr, "unknown command:", cmd)
		usage()
		os.Exit(2)
	}
}

func doGet(client *http.Client, server, path string) (string, error) {
	base := strings.TrimSuffix(server, "/")
	resp, err := client.Get(base + path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return string(b), nil
	}
	out, _ := json.MarshalIndent(v, "", "  ")
	return string(out), nil
}

func usage() {
	fmt.Print(`peanut - Peanut Home Server client

usage:
  peanut status                 server status (version, store, machines)
  peanut health                 capacity + integrity health
  peanut machines               registered machines
  peanut enroll <name>          register this machine with the server
  peanut version                client version
  peanut help                   this help

flags (all commands):
  --server <url>                default https://127.0.0.1:9465
  --ca <file>                   pin CA certificate
  --insecure                    skip TLS verification (dev only)
`)
}

func newClient(server, ca string, insecure bool) *http.Client {
	tr := &http.Transport{}
	if ca != "" {
		pool := x509.NewCertPool()
		data, err := os.ReadFile(ca)
		if err != nil {
			fatal(err)
		}
		if !pool.AppendCertsFromPEM(data) {
			fatal(fmt.Errorf("no certs found in %s", ca))
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	} else if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

// reorderFlags moves flag tokens (and their values) ahead of positional
// arguments, so "peanut enroll my-pc --ca x" parses the same as
// "peanut enroll --ca x my-pc" (Go's flag package stops at the first
// non-flag argument).
func reorderFlags(args []string) []string {
	valFlags := map[string]bool{"-server": true, "--server": true, "-ca": true, "--ca": true}
	flags := []string{}
	pos := []string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if valFlags[a] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "peanut:", err)
	os.Exit(1)
}

func osName() string {
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "darwin":
		return "macos"
	default:
		return "linux"
	}
}
