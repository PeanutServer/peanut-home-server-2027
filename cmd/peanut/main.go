package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/peanut-hs/peanut/internal/beacon"
	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		// First run: this machine has never enrolled and there is a
		// terminal to ask questions on - walk the user straight into
		// enrollment instead of dumping help text. The /nut/ portal
		// downloads land here: run the file, answer two questions,
		// and the machine is backed up.
		if loadClientConfig().Server == "" && isTTY() {
			fmt.Println("PeanutServer 2027 - this machine is not backed up yet.")
			srv, caFile := discoverShell()
			name := prompt("Name this nut, which will be backed up into the Shell", defaultName())
			doEnroll(srv, caFile, false, name)
			return
		}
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
		if *server == "" || *ca == "" {
			// The enrolled Shell (client.toml) is the source of truth:
			// its server URL and pinned CA. The localhost default only
			// applies to a machine that has never enrolled.
			rs, rca, _ := resolvedServer(*server, *ca)
			*server, *ca = rs, rca
		}
		if *server == "" {
			*server = "https://127.0.0.1:9465"
		}
		client := newClient(*server, *ca, *insecure)
		// D8: /api/machines is no longer public. An enrolled nut sends
		// its own client.toml token so `peanut machines` keeps working.
		tok := ""
		if cmd == "machines" {
			_, _, tok = resolvedServer(*server, *ca)
		}
		out, err := doGet(client, *server, "/api/"+cmd, tok)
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
	case "backup":
		dir := fs.Arg(0)
		doBackup(*server, *ca, *insecure, dir)
	case "restore":
		srcPath := fs.Arg(0)
		dest := ""
		if fs.NArg() >= 2 {
			dest = fs.Arg(1)
		}
		doRestore(*server, *ca, *insecure, srcPath, dest)
	case "schedule":
		when := fs.Arg(0)
		doSchedule(*server, *ca, *insecure, when)
	case "watch":
		doWatch(*insecure, fs.Arg(0))
	case "version":
		// Report the product version, the same one the /nut/ portal
		// names the download after - a nut should never wonder which
		// Shell build it belongs to.
		v := &config.Config{}
		fmt.Println("peanut " + v.Version())
	case "help", "--help", "-h":
		usage()
	default:
		fmt.Fprintln(os.Stderr, "unknown command:", cmd)
		usage()
		os.Exit(2)
	}
}

// doEnroll registers this machine as a nut and saves the client config.
// If the name is already enrolled, the Shell requires the existing token
// to prove ownership (D9 re-enroll gate). A machine that still has its
// client.toml retries automatically with the saved token; otherwise the
// user is prompted for it.
//
// D9: enroll also mints this machine's mTLS identity — a P-256 key and
// a CSR the Shell signs into a client cert. The key stays here (0600);
// every later call presents the cert. A keygen failure is not fatal:
// the Shell still enrolls the nut token-only (the bearer-token grace
// path), and the nut keeps working.
func doEnroll(serverURL, caFile string, insecure bool, name string) {
	client := newClient(serverURL, caFile, insecure)
	tok := ""
	if cfg := loadClientConfig(); cfg.Token != "" && cfg.Server == serverURL {
		tok = cfg.Token
	}
	csrB64, keyPEM, err := makeNutIdentity(name)
	if err != nil {
		fmt.Printf("  (note: enrolling without a client cert: %v)\n", err)
	}
	enrollAttempt(client, serverURL, caFile, name, tok, csrB64, keyPEM)
}

// makeNutIdentity generates the nut's mTLS identity: a fresh P-256 key
// and a self-signed CSR with CN = the nut name (the Shell checks that
// CN == the machine name before signing). Returns the CSR as base64
// DER (the enroll body's "csr" field) and the key as SEC1 PEM.
func makeNutIdentity(name string) (csrB64 string, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", nil, fmt.Errorf("generate key: %w", err)
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: name},
	}, key)
	if err != nil {
		return "", nil, fmt.Errorf("create csr: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", nil, fmt.Errorf("marshal key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(csrDER),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

func enrollAttempt(client *http.Client, serverURL, caFile, name, token, csrB64 string, keyPEM []byte) {
	payload := map[string]string{"name": name, "os": osName(), "token": token}
	if csrB64 != "" {
		payload["csr"] = csrB64
	}
	body, _ := json.Marshal(payload)
	resp, err := client.Post(serverURL+"/api/machines/enroll", "application/json", strings.NewReader(string(body)))
	if err != nil {
		fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	out := strings.TrimSpace(string(b))
	if resp.StatusCode == http.StatusForbidden && token == "" && isTTY() {
		fmt.Println()
		fmt.Println("This nut name is already enrolled — the Shell wants its token")
		fmt.Println("to prove ownership. Find it in client.toml on that machine,")
		fmt.Println("or ask an admin to reset it.")
		t := strings.TrimSpace(prompt("Token", ""))
		if t == "" {
			fatal(fmt.Errorf("re-enroll cancelled"))
		}
		enrollAttempt(client, serverURL, caFile, name, t, csrB64, keyPEM)
		return
	}
	if resp.StatusCode != 200 {
		fatal(fmt.Errorf("HTTP %d: %s", resp.StatusCode, out))
	}
	var r struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Token string `json:"token"`
		Cert  string `json:"cert"`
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
	// D9: the Shell signed our CSR — keep the cert + key together so
	// every later call speaks mTLS. An empty cert means the Shell is
	// pre-D9 (or we enrolled token-only): the token grace path covers
	// it and nothing breaks.
	if r.Cert != "" && len(keyPEM) > 0 {
		if err := saveClientCert(r.Cert, keyPEM); err != nil {
			fmt.Printf("  (client cert not saved: %v)\n", err)
		} else {
			fmt.Println("  mTLS identity saved (client.crt + client.key) — every call now presents it")
		}
	}
	// Enrollment is half the job: the Shell's admin panel is where
	// this nut's backup schedule and settings live. Point the user
	// straight at it so the wizard never dead-ends on a CLI line.
	fmt.Println()
	fmt.Println("To configure backup for this Nut to your secure Shell, log in to")
	fmt.Println("your admin panel on the Shell at " + serverURL)
}

// saveClientCert writes the Shell-signed client cert and its key beside
// client.toml (both 0600; the key is this machine's identity).
func saveClientCert(certPEM string, keyPEM []byte) error {
	dir, err := clientConfigDir()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "client.crt"), []byte(certPEM), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "client.key"), keyPEM, 0o600)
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
			if sh.Num > 0 {
				fmt.Printf("  %d. %s — Shell %d %q, %d nuts registered\n", i+1, sh.Addr, sh.Num, sh.Shell, sh.Machines)
			} else {
				fmt.Printf("  %d. %s — Shell %q, %d nuts registered\n", i+1, sh.Addr, sh.Shell, sh.Machines)
			}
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
	// An HTTP-only Shell (the v0.5.0 default) has no CA to pin: ask the
	// Shell which scheme it speaks, fetch/pin a CA only over TLS, and
	// record the real scheme so client.toml stays truthful.
	if !shellWantsTLS(serverURL) {
		if strings.HasPrefix(serverURL, "https://") {
			serverURL = "http://" + strings.TrimPrefix(serverURL, "https://")
		}
		caFile = ""
		return serverURL, caFile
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
	Num      int // the Shell's LAN number (0 = unnumbered)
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
				Shell       string `json:"shell"`
				ShellNumber int    `json:"shell_number"`
				Hostname    string `json:"hostname"`
				Store       struct {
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
			ch <- res{s: shellFound{Addr: host, Shell: name, Num: st.ShellNumber, Machines: st.Store.Machines}, ok: true}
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

// doGet fetches a JSON endpoint and pretty-prints it. token (optional,
// D8) is sent as a bearer credential — /api/machines is no longer
// public, so an enrolled nut lists the fleet with its client.toml token.
func doGet(client *http.Client, server, path string, token ...string) (string, error) {
	base := strings.TrimSuffix(server, "/")
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		return "", err
	}
	if len(token) > 0 && token[0] != "" {
		req.Header.Set("Authorization", "Bearer "+token[0])
	}
	resp, err := client.Do(req)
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
  peanut backup <dir>           back up a directory tree into the Shell
  peanut restore <path> [dest]  restore a backed-up file from the Shell
  peanut schedule <when>        tell the Shell this nut's backup schedule
  peanut watch <dir>          listen for Shell backup nudges (D7 fallback; OS scheduler is primary)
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
	attachClientCert(tr)
	return &http.Client{Transport: schemeFallback{tr}, Timeout: 30 * time.Second}
}

// shellWantsTLS reports whether the Shell at serverURL serves TLS. Its
// /api/status says so ("tls"); HTTP-only Shells (the v0.5.0 default)
// have no CA to pin, so enrollment skips the CA fetch for them.
func shellWantsTLS(serverURL string) bool {
	c := newClient(serverURL, "", true)
	resp, err := c.Get(serverURL + "/api/status")
	if err != nil {
		return true // unreachable or unknown: assume TLS, fail loud later
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var st struct {
		TLS *bool `json:"tls"`
	}
	if json.Unmarshal(b, &st) != nil || st.TLS == nil {
		return true
	}
	return *st.TLS
}

// schemeFallback retries a request against the opposite URL scheme when
// the configured one fails at the TLS layer. A plain-HTTP Shell (the
// v0.5.0 default) answers https:// with handshake garbage; an older
// client.toml pinning https:// keeps working instead of failing with a
// wall of TLS noise.
type schemeFallback struct{ base http.RoundTripper }

func (f schemeFallback) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.base.RoundTrip(req)
	if err == nil || !isTLSSchemeError(err) {
		return resp, err
	}
	swapped := *req.URL
	if swapped.Scheme == "https" {
		swapped.Scheme = "http"
	} else {
		swapped.Scheme = "https"
	}
	r2 := req.Clone(req.Context())
	r2.URL = &swapped
	return f.base.RoundTrip(r2)
}

func isTLSSchemeError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "first record does not look like") ||
		strings.Contains(s, "TLS handshake") ||
		strings.Contains(s, "gave HTTP response to HTTPS client") ||
		strings.Contains(s, "bad record MAC") ||
		strings.Contains(s, "record overflow")
}

// attachClientCert wires this nut's client cert (client.crt +
// client.key, saved at enroll; D9) into the transport so EVERY call
// presents it — backup, restore, schedule, status, all of it. Missing
// files = a pre-D9 enrolment: the bearer-token grace path covers it and
// nothing changes.
func attachClientCert(tr *http.Transport) {
	dir, err := clientConfigDir()
	if err != nil {
		return
	}
	cert, err := tls.LoadX509KeyPair(
		filepath.Join(dir, "client.crt"),
		filepath.Join(dir, "client.key"))
	if err != nil {
		return
	}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	tr.TLSClientConfig.Certificates = append(tr.TLSClientConfig.Certificates, cert)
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

// ---- backup / restore (Phase 2) ----

type clientCfg struct {
	Server string `toml:"server"`
	Name   string `toml:"name"`
	Token  string `toml:"token"`
	CAFile string `toml:"ca_file"`
}

func loadClientConfig() clientCfg {
	dir, err := clientConfigDir()
	if err != nil {
		return clientCfg{}
	}
	b, err := os.ReadFile(filepath.Join(dir, "client.toml"))
	if err != nil {
		return clientCfg{}
	}
	var c clientCfg
	if err := toml.Unmarshal(b, &c); err != nil {
		return clientCfg{}
	}
	return c
}

func resolvedServer(serverFlag, caFlag string) (server, ca, token string) {
	cfg := loadClientConfig()
	server = serverFlag
	if server == "" && cfg.Server != "" {
		server = cfg.Server
	}
	ca = caFlag
	if ca == "" && cfg.CAFile != "" {
		ca = cfg.CAFile
	}
	return server, ca, cfg.Token
}

type manifestEntry struct {
	Mtime   int64    `json:"mtime"`
	Size    int64    `json:"size"`
	Path    string   `json:"path"`
	Objects []string `json:"objects"`
}

func manifestPath() (string, error) {
	dir, err := clientConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "manifest.json"), nil
}

func loadManifest() map[string]manifestEntry {
	p, err := manifestPath()
	if err != nil {
		return map[string]manifestEntry{}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return map[string]manifestEntry{}
	}
	m := map[string]manifestEntry{}
	json.Unmarshal(b, &m)
	return m
}

func saveManifest(m map[string]manifestEntry) {
	p, err := manifestPath()
	if err != nil {
		return
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(p, b, 0o600)
}

// authed issues a request carrying the nut's bearer token.
func authed(client *http.Client, method, url, token, ctype string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return client.Do(req)
}

func uploadObject(client *http.Client, server, token, sha string, data []byte) (existed bool, err error) {
	resp, err := authed(client, http.MethodPut,
		strings.TrimSuffix(server, "/")+"/api/objects/"+sha, token, "application/octet-stream", bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var r struct {
		Existed bool `json:"existed"`
	}
	json.Unmarshal(b, &r)
	return r.Existed, nil
}

// backupFile chunks a file into content-addressed objects, uploads the ones
// not already uploaded this run, and returns its ordered object list.
func backupFile(client *http.Client, server, token string, abs string, uploaded map[string]bool) (objects []string, newChunks, dupChunks int, newBytes int64, err error) {
	f, err := os.Open(abs)
	if err != nil {
		return
	}
	defer f.Close()
	buf := make([]byte, store.ObjectSize)
	for {
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			chunk := buf[:n]
			sum := sha256.Sum256(chunk)
			sha := hex.EncodeToString(sum[:])
			objects = append(objects, sha)
			if !uploaded[sha] {
				existed, uerr := uploadObject(client, server, token, sha, chunk)
				if uerr != nil {
					return nil, 0, 0, 0, uerr
				}
				uploaded[sha] = true
				if existed {
					dupChunks++
				} else {
					newChunks++
					newBytes += int64(len(chunk))
				}
			} else {
				dupChunks++
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return nil, 0, 0, 0, rerr
		}
	}
	return
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

type backupStats struct {
	FilesChanged int
	FilesSkipped int
	NewChunks    int
	DupChunks    int
	NewBytes     int64
}

// runBackup walks absDir, uploads changed files as content-addressed
// objects, registers them in the Shell's file index, and stamps the
// machine's last-backup. Shared by the one-shot `peanut backup` CLI and
// the persistent `peanut watch` fallback listener.
func runBackup(absDir, server, token string, client *http.Client) (backupStats, error) {
	var st backupStats
	uploaded := map[string]bool{}
	m := loadManifest()
	werr := filepath.WalkDir(absDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		rel, rerr := filepath.Rel(absDir, p)
		if rerr != nil {
			return nil
		}
		mtime := info.ModTime().Unix()
		size := info.Size()
		if e, ok := m[p]; ok && e.Mtime == mtime && e.Size == size {
			st.FilesSkipped++
			return nil
		}
		objects, nc, dc, nb, uerr := backupFile(client, server, token, p, uploaded)
		if uerr != nil {
			return uerr
		}
		payload, _ := json.Marshal(map[string]any{
			"path": rel, "mtime": mtime, "size": size, "objects": objects,
		})
		resp, perr := authed(client, http.MethodPost,
			strings.TrimSuffix(server, "/")+"/api/files", token, "application/json", bytes.NewReader(payload))
		if perr != nil {
			return perr
		}
		rb, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("register file: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
		}
		st.FilesChanged++
		st.NewChunks += nc
		st.DupChunks += dc
		st.NewBytes += nb
		m[p] = manifestEntry{Mtime: mtime, Size: size, Path: rel, Objects: objects}
		return nil
	})
	if werr != nil {
		return st, werr
	}
	// Stamp the machine's last-backup: the Shell's schedule monitor and
	// stale detection read it to decide when the nut is overdue.
	resp, err := authed(client, http.MethodPost,
		strings.TrimSuffix(server, "/")+"/api/machines/backup", token, "application/json", bytes.NewReader([]byte("{}")))
	if err != nil {
		return st, err
	}
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("stamping backup: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	saveManifest(m)
	return st, nil
}

func doBackup(serverFlag, caFlag string, insecure bool, dir string) {
	if dir == "" {
		fatal(fmt.Errorf("usage: peanut backup <directory>"))
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		fatal(err)
	}
	server, ca, token := resolvedServer(serverFlag, caFlag)
	if server == "" {
		fatal(fmt.Errorf("no server - run: peanut enroll, or pass --server"))
	}
	if token == "" {
		fatal(fmt.Errorf("not enrolled (no token found) - run: peanut enroll first"))
	}
	client := newClient(server, ca, insecure)
	st, err := runBackup(absDir, server, token, client)
	if err != nil {
		fatal(err)
	}
	fmt.Printf("Backed up %s into the Shell\n", dir)
	fmt.Printf("  files:   %d changed, %d unchanged (skipped)\n", st.FilesChanged, st.FilesSkipped)
	fmt.Printf("  objects: %d new (%s), %d dedup hits\n", st.NewChunks, humanBytes(st.NewBytes), st.DupChunks)
}

func doRestore(serverFlag, caFlag string, insecure bool, src, dest string) {
	if src == "" {
		fatal(fmt.Errorf("usage: peanut restore <path-on-shell> [destination]"))
	}
	server, ca, token := resolvedServer(serverFlag, caFlag)
	if server == "" {
		fatal(fmt.Errorf("no server - run: peanut enroll, or pass --server"))
	}
	if token == "" {
		fatal(fmt.Errorf("not enrolled (no token found) - run: peanut enroll first"))
	}
	client := newClient(server, ca, insecure)
	u := strings.TrimSuffix(server, "/") + "/api/files?path=" + url.QueryEscape(src)
	resp, err := authed(client, http.MethodGet, u, token, "", nil)
	if err != nil {
		fatal(err)
	}
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal(fmt.Errorf("no such file on the Shell: %s", strings.TrimSpace(string(rb))))
	}
	var f struct {
		Objects []string `json:"objects"`
		Size    int64    `json:"size"`
	}
	if err := json.Unmarshal(rb, &f); err != nil {
		fatal(err)
	}
	out := dest
	if out == "" {
		cwd, _ := os.Getwd()
		out = filepath.Join(cwd, filepath.FromSlash(src))
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		fatal(err)
	}
	of, err := os.Create(out)
	if err != nil {
		fatal(err)
	}
	defer of.Close()
	for _, sha := range f.Objects {
		or, err := authed(client, http.MethodGet,
			strings.TrimSuffix(server, "/")+"/api/objects/"+sha, token, "", nil)
		if err != nil {
			fatal(err)
		}
		if or.StatusCode != http.StatusOK {
			or.Body.Close()
			fatal(fmt.Errorf("fetching object %s: HTTP %d", sha, or.StatusCode))
		}
		if _, err := io.Copy(of, or.Body); err != nil {
			or.Body.Close()
			fatal(err)
		}
		or.Body.Close()
	}
	fmt.Printf("Restored %s (%s) to %s\n", src, humanBytes(f.Size), out)
}

// doSchedule tells the Shell this nut's backup schedule (DESIGN D7). The
// nut's own OS scheduler (systemd timer / Task Scheduler) stays primary;
// the Shell keeps the schedule as the secondary fallback record.
func doSchedule(serverFlag, caFlag string, insecure bool, when string) {
	if when == "" {
		fatal(fmt.Errorf("usage: peanut schedule <when>  (e.g. peanut schedule 10:00)"))
	}
	server, ca, token := resolvedServer(serverFlag, caFlag)
	if server == "" {
		fatal(fmt.Errorf("no server - run: peanut enroll, or pass --server"))
	}
	if token == "" {
		fatal(fmt.Errorf("not enrolled (no token found) - run: peanut enroll first"))
	}
	client := newClient(server, ca, insecure)
	payload, _ := json.Marshal(map[string]string{"schedule": when})
	resp, err := authed(client, http.MethodPost,
		strings.TrimSuffix(server, "/")+"/api/machines/schedule", token, "application/json", bytes.NewReader(payload))
	if err != nil {
		fatal(err)
	}
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fatal(fmt.Errorf("set schedule: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb))))
	}
	fmt.Printf("Told the Shell: back up this nut at %s\n", when)
	fmt.Println("(the nut's own scheduler runs it; the Shell keeps this as the fallback record)")
}

// doWatch is the nut's persistent fallback listener (DESIGN D7). It listens
// on the beacon port for the Shell's backup-nudge frames addressed to this
// nut and runs a backup when one arrives (idempotent by nonce). The nut's
// own OS scheduler (cron / systemd timer / Task Scheduler) runs
// `peanut backup` on schedule (primary); this catches the case where that
// missed - a power cycle, a scheduler that didn't fire, clock skew.
func doWatch(insecure bool, dir string) {
	if dir == "" {
		fatal(fmt.Errorf("usage: peanut watch <directory>  (runs until stopped)"))
	}
	cfg := loadClientConfig()
	server, ca, token := resolvedServer("", "")
	if server == "" {
		fatal(fmt.Errorf("no server - run: peanut enroll, or pass --server"))
	}
	if token == "" {
		fatal(fmt.Errorf("not enrolled (no token found) - run: peanut enroll first"))
	}
	if cfg.Name == "" {
		fatal(fmt.Errorf("no machine name in the client config - run: peanut enroll first"))
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		fatal(err)
	}
	client := newClient(server, ca, insecure)
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: beacon.Port})
	if err != nil {
		fatal(fmt.Errorf("beacon port busy: %w (is another peanut listener running?)", err))
	}
	defer conn.Close()
	beacon.SetBroadcast(conn)
	fmt.Printf("peanut watch: listening for Shell nudges for nut %q (Ctrl-C to stop)\n", cfg.Name)
	fmt.Printf("  backing up %s on nudge (your OS scheduler is primary)\n", absDir)
	buf := make([]byte, 1024)
	lastNonce := ""
	for {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		n, from, rerr := conn.ReadFromUDP(buf)
		if rerr != nil {
			continue // read timeout (loop continues) or a transient socket hiccup
		}
		var ad beacon.Ad
		if json.Unmarshal(buf[:n], &ad) != nil || ad.Kind != beacon.KindBackup || ad.Nut != cfg.Name {
			continue
		}
		if ad.Nonce == "" || ad.Nonce == lastNonce {
			continue // not a nudge, or already acted on
		}
		lastNonce = ad.Nonce
		fmt.Printf("\n[nudge %s from %s] running backup...\n", ad.Nonce, from.IP)
		st, berr := runBackup(absDir, server, token, client)
		if berr != nil {
			fmt.Printf("  backup failed: %v (will retry on the next nudge)\n", berr)
			continue
		}
		fmt.Printf("  files: %d changed, %d skipped; objects: %d new (%s), %d dedup\n",
			st.FilesChanged, st.FilesSkipped, st.NewChunks, humanBytes(st.NewBytes), st.DupChunks)
	}
}
