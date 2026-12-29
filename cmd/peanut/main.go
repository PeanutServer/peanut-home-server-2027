package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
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
	server := fs.String("server", "", "peanutd endpoint (enroll: discovered on the LAN if omitted)")
	ca := fs.String("ca", "", "CA cert for pinning (enroll: downloaded from the Shell if omitted)")
	insecure := fs.Bool("insecure", false, "skip TLS verification (dev)")
	fs.Parse(reorderFlags(os.Args[2:]))

	switch cmd {
	case "status", "health", "machines":
		if *server == "" {
			*server = "https://127.0.0.1:9465"
		}
		client := newClient(*server, *ca, *insecure)
		out, err := doGet(client, *server, "/api/"+cmd)
		if err != nil {
			fatal(err)
		}
		fmt.Println(out)
	case "enroll":
		name := ""
		if fs.NArg() >= 1 {
			name = fs.Arg(0)
		}
		if *server == "" {
			if name != "" {
				// legacy one-liner: peanut enroll <name> on the Shell itself
				*server = "https://127.0.0.1:9465"
			} else if !isTTY() {
				fatal(fmt.Errorf("no --server and no terminal for the enrollment questions"))
			} else {
				srv, caFile := discoverShell()
				*server = srv
				*ca = caFile
			}
		}
		if name == "" {
			if isTTY() {
				name = prompt("Name this nut, which will be backed up into the Shell", defaultName())
			} else {
				name = defaultName()
			}
		}
		doEnroll(*server, *ca, *insecure, name)
	case "version":
		fmt.Println("peanut 0.2.0")
	case "help", "--help", "-h":
		usage()
	default:
		fmt.Fprintln(os.Stderr, "unknown command:", cmd)
		usage()
		os.Exit(2)
	}
}

// doEnroll registers this machine as a nut and saves the client config.
func doEnroll(serverURL, caFile string, insecure bool, name string) {
	client := newClient(serverURL, caFile, insecure)
	body, _ := json.Marshal(map[string]string{"name": name, "os": osName()})
	resp, err := client.Post(serverURL+"/api/machines/enroll", "application/json", strings.NewReader(string(body)))
	if err != nil {
		fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	out := strings.TrimSpace(string(b))
	if resp.StatusCode != 200 {
		fatal(fmt.Errorf("HTTP %d: %s", resp.StatusCode, out))
	}
	var r struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		fatal(err)
	}
	fmt.Printf("Enrolled %q as a nut of this Shell (id %s).\n", r.Name, r.ID)
	fmt.Printf("  token: %s\n", r.Token)
	cfgPath, err := saveClientConfig(serverURL, r.Name, r.Token, caFile)
	if err != nil {
		fmt.Printf("  (client config not saved: %v)\n", err)
	} else {
		fmt.Printf("  saved: %s\n", cfgPath)
	}
}

// discoverShell scans the local network for Shells, lets the admin pick
// one, and pins its self-signed CA (D4: no public CA, no internet needed).
func discoverShell() (serverURL, caFile string) {
	fmt.Println("Looking for Shells running on your local network ...")
	shells := discoverShells()
	if len(shells) == 0 {
		fmt.Println("  none found — type an address.")
	} else {
		for i, sh := range shells {
			fmt.Printf("  %d. %s — Shell %q, %d nuts registered\n", i+1, sh.Addr, sh.Shell, sh.Machines)
		}
	}
	ans := prompt("Pick a shell from this list we found running on your local network (number, or an address)", "")
	if ans == "" && len(shells) == 1 {
		ans = "1"
	}
	if ans == "" {
		fatal(fmt.Errorf("no shell selected"))
	}
	serverURL = ans
	if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(shells) {
		serverURL = shells[n-1].Addr
	}
	if !strings.Contains(serverURL, "://") {
		if !strings.Contains(serverURL, ":") {
			serverURL += ":9465"
		}
		serverURL = "https://" + serverURL
	}
	caBytes, err := fetchCA(serverURL)
	if err != nil {
		fatal(fmt.Errorf("fetching CA from %s: %v", serverURL, err))
	}
	caFile, err = saveClientCA(caBytes)
	if err != nil {
		fatal(err)
	}
	return serverURL, caFile
}

type shellFound struct {
	Addr     string // host:port
	Shell    string
	Machines int
}

// discoverShells probes the local subnet (max /24) for peanutd on :9465.
func discoverShells() []shellFound {
	first, last, ok := localSubnet()
	if !ok {
		return nil
	}
	type res struct {
		s  shellFound
		ok bool
	}
	ch := make(chan res, last-first+1)
	for v := first; v <= last; v++ {
		ip := ip4String(v)
		go func(ip string) {
			host := net.JoinHostPort(ip, "9465")
			conn, err := net.DialTimeout("tcp", host, 300*time.Millisecond)
			if err != nil {
				ch <- res{}
				return
			}
			conn.Close()
			c := newClient("https://"+host, "", true) // insecure: CA unknown yet
			resp, err := c.Get("https://" + host + "/api/status")
			if err != nil {
				ch <- res{}
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			var st struct {
				Shell    string `json:"shell"`
				Hostname string `json:"hostname"`
				Store    struct {
					Machines int `json:"machines"`
				} `json:"store"`
			}
			if json.Unmarshal(b, &st) != nil {
				ch <- res{}
				return
			}
			name := st.Shell
			if name == "" {
				name = st.Hostname
			}
			ch <- res{s: shellFound{Addr: host, Shell: name, Machines: st.Store.Machines}, ok: true}
		}(ip)
	}
	var out []shellFound
	deadline := time.After(6 * time.Second)
	for v := first; v <= last; v++ {
		select {
		case r := <-ch:
			if r.ok {
				out = append(out, r.s)
			}
		case <-deadline:
			sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
			return out
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

// localSubnet returns the first/last IP to probe for the first
// non-loopback IPv4 interface: its subnet when it is a /24 or smaller,
// otherwise the /24 slice containing the interface's own address
// (Docker/VLAN networks are commonly /16 — probing all of them from a
// CLI would take minutes).
func localSubnet() (first, last uint32, ok bool) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0, 0, false
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			cn, isNet := a.(*net.IPNet)
			if !isNet {
				continue
			}
			v4 := cn.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			v4u := uint32(v4[0])<<24 | uint32(v4[1])<<16 | uint32(v4[2])<<8 | uint32(v4[3])
			ones, bits := cn.Mask.Size()
			if ones < 8 {
				continue // /7 is bigger than any LAN
			}
			if bits-ones > 8 {
				slice := v4u &^ uint32(0xff)
				return slice + 1, slice + 254, true
			}
			mask := ^uint32(0) << uint(bits-ones)
			netIP := v4u & mask
			return netIP + 1, netIP + (1 << uint(bits-ones)) - 1, true
		}
	}
	return 0, 0, false
}

func ip4String(v uint32) string {
	return fmt.Sprintf("%d.%d.%d.%d", v>>24, (v>>16)&255, (v>>8)&255, v&255)
}

// fetchCA downloads the Shell's self-signed CA (it is public — pinning
// happens by storing it, not by secrecy).
func fetchCA(serverURL string) ([]byte, error) {
	c := newClient(serverURL, "", true)
	resp, err := c.Get(serverURL + "/api/ca")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if !strings.Contains(string(b), "BEGIN CERTIFICATE") {
		return nil, fmt.Errorf("no PEM certificate in response")
	}
	return b, nil
}

// client config: ~/.config/peanut/{ca.crt,client.toml}
func clientConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".config", "peanut")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func saveClientCA(pemBytes []byte) (string, error) {
	dir, err := clientConfigDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(p, pemBytes, 0o600); err != nil {
		return "", err
	}
	return p, nil
}

func saveClientConfig(serverURL, name, token, caFile string) (string, error) {
	dir, err := clientConfigDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "client.toml")
	content := fmt.Sprintf("server = %q\nname = %q\ntoken = %q\nca_file = %q\n",
		serverURL, name, token, caFile)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		return "", err
	}
	return p, nil
}

var in = bufio.NewReader(os.Stdin)

func prompt(label, def string) string {
	if def != "" {
		label += " [" + def + "] "
	} else {
		label += " "
	}
	fmt.Print(label)
	line, err := in.ReadString('\n')
	if err != nil && line == "" {
		fmt.Println()
		os.Exit(1)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

func isTTY() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func defaultName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "nut"
	}
	return h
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

A Shell is the server: it holds every backup for the household and is
where administration happens. Each backed-up machine is a nut, enrolled
into a Shell from that machine.

usage:
  peanut enroll                 interactive: find a Shell on the LAN, name this nut
  peanut enroll <name>          register this machine (--server, or local Shell)
  peanut status                 server status (shell name, store, nuts)
  peanut health                 capacity + integrity health
  peanut machines               registered nuts
  peanut version                client version
  peanut help                   this help

flags (all commands):
  --server <url>                default: discovered (enroll) or https://127.0.0.1:9465
  --ca <file>                   pin CA certificate (enroll: downloaded if omitted)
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
