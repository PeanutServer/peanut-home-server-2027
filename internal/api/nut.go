package api

import (
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
)

// nutdist holds the client installers the /nut/ portal hands out: the
// Windows client, one .deb per CPU architecture (the whole Debian
// family), and one .rpm (the whole Red Hat family). build-dist.sh fills
// this directory before peanutd is built, so the packages ride inside
// the daemon: a Shell can serve its own clients to every machine on the
// LAN with no internet and no package repository.
//
// The README.md in that directory is committed so a fresh clone still
// builds (the artifacts themselves are generated and gitignored).
//
//go:embed nutdist
var nutDist embed.FS

// nutArtifact is one downloadable client package.
type nutArtifact struct {
	file string // path inside the embedded nutdist tree
	name string // download filename; %s is this Shell's version
	ct   string // Content-Type
}

// nutArtifacts maps every URL under /nut/ to a package. The aliases
// exist so `wget http://shell/nut/ubuntu` and `wget http://shell/nut/
// rocky` each land on the right package for the distro family: one
// name per family, plus every family member. Windows gets a single
// 32-bit build that runs on XP through 11 (64-bit Windows runs it
// through WOW64).
var nutArtifacts = map[string]nutArtifact{
	// Windows (one 32-bit build for the whole XP..11 range).
	"windows": {"peanut.exe", "peanut-%s.exe", "application/octet-stream"},
	"win":     {"peanut.exe", "peanut-%s.exe", "application/octet-stream"},
	"exe":     {"peanut.exe", "peanut-%s.exe", "application/octet-stream"},

	// Debian family -> one .deb (amd64).
	"debian": {"peanut-amd64.deb", "peanut-%s-amd64.deb", "application/vnd.debian.binary-package"},
	"ubuntu": {"peanut-amd64.deb", "peanut-%s-amd64.deb", "application/vnd.debian.binary-package"},
	"zorin":  {"peanut-amd64.deb", "peanut-%s-amd64.deb", "application/vnd.debian.binary-package"},
	"mint":   {"peanut-amd64.deb", "peanut-%s-amd64.deb", "application/vnd.debian.binary-package"},
	"pop":    {"peanut-amd64.deb", "peanut-%s-amd64.deb", "application/vnd.debian.binary-package"},
	"popos":  {"peanut-amd64.deb", "peanut-%s-amd64.deb", "application/vnd.debian.binary-package"},
	"deb":    {"peanut-amd64.deb", "peanut-%s-amd64.deb", "application/vnd.debian.binary-package"},

	// Red Hat family -> one .rpm (x86_64).
	"redhat": {"peanut.rpm", "peanut-%s.x86_64.rpm", "application/x-rpm"},
	"fedora": {"peanut.rpm", "peanut-%s.x86_64.rpm", "application/x-rpm"},
	"rhel":   {"peanut.rpm", "peanut-%s.x86_64.rpm", "application/x-rpm"},
	"rocky":  {"peanut.rpm", "peanut-%s.x86_64.rpm", "application/x-rpm"},
	"rpm":    {"peanut.rpm", "peanut-%s.x86_64.rpm", "application/x-rpm"},

	// ARM (Raspberry Pi and friends) -> the arm64 .deb.
	"arm64":   {"peanut-arm64.deb", "peanut-%s-arm64.deb", "application/vnd.debian.binary-package"},
	"aarch64": {"peanut-arm64.deb", "peanut-%s-arm64.deb", "application/vnd.debian.binary-package"},
}

// registerNutRoutes hangs the /nut/ portal and its download endpoints
// off the mux. Public - no login - because this is the front door for
// new machines: anyone on the LAN who can reach the Shell can download
// a client for it.
func (s *Server) registerNutRoutes() {
	s.mux.HandleFunc("/nut", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/nut" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/nut/", http.StatusMovedPermanently)
	})
	s.mux.HandleFunc("/nut/", s.handleNut)
}

// handleNut serves the portal page (/nut/) and the client packages
// behind it (/nut/windows, /nut/debian, /nut/ubuntu, /nut/redhat, ...).
// Every path is resolved through the fixed nutArtifacts map - nothing
// here touches the filesystem with a user-controlled name.
func (s *Server) handleNut(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	p := strings.Trim(strings.TrimPrefix(r.URL.Path, "/nut"), "/")
	if p == "" {
		s.renderNutPortal(w, r)
		return
	}
	art, ok := nutArtifacts[p]
	if !ok {
		http.Error(w, "no such download - see /nut/ for the list", http.StatusNotFound)
		return
	}
	b, err := fs.ReadFile(nutDist, "nutdist/"+art.file)
	if err != nil {
		http.Error(w, "this Shell was built without client packages - run ./build-dist.sh and rebuild", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", art.ct)
	w.Header().Set("Content-Disposition", `attachment; filename="`+fmt.Sprintf(art.name, s.cfg.Version())+`"`)
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if r.Method == http.MethodHead {
		return
	}
	w.Write(b)
}

// nutPortalData is everything the /nut/ page needs to name this Shell
// and print copy-pasteable install commands for it.
type nutPortalData struct {
	Version    string
	ShellTitle string // "Shell 1 - TestShell" or "Peanut Shell"
	DebCmd     string // wget + dpkg one-liner block
	RpmCmd     string // wget + rpm one-liner block
	ArmCmd     string // wget line for the ARM .deb
}

var nutPortalTmpl = template.Must(template.New("nut").Parse(nutPortalHTML))

const nutPortalHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>PeanutServer 2027 - add a computer</title>
<link rel="icon" href="/api/mascot" type="image/png">
<style>
  :root{
    --bg:#0a1a2e; --panel:#122b47; --panel2:#1b3a5e; --line:#2a4d74;
    --ink:#e3edf8; --dim:#94abc4; --pea:#8fb23f; --pea2:#a6c95b;
  }
  *{box-sizing:border-box}
  body{margin:0;background:var(--bg);color:var(--ink);
       font:15px/1.55 system-ui,-apple-system,"Segoe UI",sans-serif}
  header{display:flex;align-items:center;gap:18px;padding:24px 26px;
         border-bottom:1px solid var(--line);max-width:960px;margin:0 auto}
  header img{width:88px;height:88px;border-radius:18px;background:#fff;padding:4px}
  header .t{font-size:22px;font-weight:650}
  header .s{color:var(--dim);font-size:13px;margin-top:2px}
  main{max-width:960px;margin:0 auto;padding:22px 20px 70px}
  .lead{color:var(--ink);font-size:16px;margin:6px 0 20px}
  .card{background:var(--panel);border:1px solid var(--line);border-radius:12px;
        padding:20px 22px;margin:16px 0}
  .osh{display:flex;align-items:baseline;gap:12px;flex-wrap:wrap;margin-bottom:14px}
  .badge{background:var(--pea);color:#20260f;font-weight:700;border-radius:8px;
         padding:4px 12px;font-size:16px}
  .osub{color:var(--dim);font-size:13px}
  a.big{display:inline-block;background:var(--pea);color:#20260f;font-weight:650;
        font-size:16px;border-radius:10px;padding:12px 22px;text-decoration:none;
        margin:4px 0 12px}
  a.big:hover{background:var(--pea2)}
  ol{margin:8px 0 2px;padding-left:22px;color:var(--ink)}
  ol li{margin:5px 0}
  .fam{border-top:1px solid var(--line);padding-top:14px;margin-top:14px}
  .famh{color:var(--dim);font-size:13px;margin-bottom:9px}
  .btns{display:flex;flex-wrap:wrap;gap:8px}
  .btns a{background:var(--panel2);border:1px solid var(--line);color:var(--ink);
          border-radius:8px;padding:8px 14px;text-decoration:none;font-size:14px}
  .btns a:hover{border-color:var(--pea);color:var(--pea2)}
  pre{background:var(--panel2);border:1px solid var(--line);border-radius:8px;
      padding:11px 13px;overflow-x:auto;font-size:13px;margin:11px 0 2px;
      white-space:pre-wrap;word-break:break-all}
  code{background:var(--panel2);border-radius:5px;padding:1px 6px;font-size:13px}
  .note{color:var(--dim);font-size:13px;margin:14px 0 0}
  footer{color:var(--dim);font-size:12px;margin-top:26px;text-align:center}
  @media (max-width:560px){header{padding:18px 16px}main{padding:16px 12px 50px}}
</style>
</head>
<body>
<header>
  <img src="/api/mascot" alt="the Peanut mascot">
  <div>
    <div class="t">PeanutServer 2027</div>
    <div class="s">Back up any computer into {{.ShellTitle}} &middot; v{{.Version}}</div>
  </div>
</header>
<main>
  <p class="lead">Download the Peanut client for this machine, run it, and it
  finds {{.ShellTitle}} on the network and starts backing it up. No internet
  needed &mdash; everything comes from this Shell.</p>

  <div class="card">
    <div class="osh"><span class="badge">Windows</span>
      <span class="osub">Windows XP through Windows 11 &mdash; 32- and 64-bit</span></div>
    <a class="big" href="/nut/windows">Download peanut.exe</a>
    <ol>
      <li>Download the file.</li>
      <li>Double-click it.</li>
      <li>Answer the two questions &mdash; the client finds this Shell and
          registers this computer. Backups then run on this Shell&rsquo;s schedule.</li>
    </ol>
  </div>

  <div class="card">
    <div class="osh"><span class="badge">Linux</span>
      <span class="osub">Debian and Red Hat families</span></div>

    <div style="display:flex;gap:10px;flex-wrap:wrap;margin-bottom:2px">
      <a class="big" href="/nut/debian">Download peanut.deb</a>
      <a class="big" href="/nut/redhat">Download peanut.rpm</a>
    </div>
    <div class="famh">.deb &rarr; Debian family &middot; .rpm &rarr; Fedora, RHEL, Rocky</div>

    <div class="famh" style="margin-bottom:6px;margin-top:14px">Next steps (same on every Linux distro):</div>
    <ol>
      <li>Download the package for your family with the buttons above.</li>
      <li>Install it: <code>sudo dpkg -i peanut.deb</code> on the Debian
          family, <code>sudo rpm -i peanut.rpm</code> on the Red Hat family.</li>
      <li>Type <code>peanut</code> and follow the prompts &mdash; the client
          finds this Shell automatically and registers this computer.</li>
    </ol>

    <div class="fam">
      <div class="famh">Prefer the command line? Copy-paste these instead
      (or use the per-distro buttons).</div>

      <div class="famh" style="margin-top:10px">Debian family &mdash; Debian, Ubuntu, Zorin, Linux Mint, Pop!_OS</div>
      <div class="btns">
        <a href="/nut/debian">Debian</a>
        <a href="/nut/ubuntu">Ubuntu</a>
        <a href="/nut/zorin">Zorin</a>
        <a href="/nut/mint">Linux Mint</a>
        <a href="/nut/pop">Pop!_OS</a>
      </div>
      <pre>{{.DebCmd}}</pre>

      <div class="famh" style="margin-top:12px">Red Hat family &mdash; Fedora, Red Hat Enterprise Linux (RHEL), Rocky Linux</div>
      <div class="btns">
        <a href="/nut/redhat">Fedora</a>
        <a href="/nut/rhel">RHEL</a>
        <a href="/nut/rocky">Rocky</a>
      </div>
      <pre>{{.RpmCmd}}</pre>

      <div class="famh" style="margin-top:12px">ARM &mdash; Raspberry Pi and friends</div>
      <div class="btns">
        <a href="/nut/arm64">peanut for ARM (.deb)</a>
      </div>
      <pre>wget {{.ArmCmd}}</pre>
    </div>

    <p class="note">Not sure which family your machine is? On Linux,
    <code>cat /etc/os-release</code> says it; Debian/Ubuntu/Mint/Zorin/
    Pop!_OS take the .deb, Fedora/RHEL/Rocky take the .rpm.</p>
  </div>

  <footer>{{.ShellTitle}} &middot; PeanutServer 2027 v{{.Version}}</footer>
</main>
</body>
</html>
`

// renderNutPortal paints the /nut/ page with this Shell's identity and
// copy-pasteable install commands built from the URL the visitor used
// (so the wget lines work verbatim from another machine on the LAN).
func (s *Server) renderNutPortal(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	base := scheme + "://" + r.Host
	// A TLS Shell presents a self-signed CA that wget does not know
	// yet, so its one-liner carries --no-check-certificate; enroll
	// (the `peanut` step below) pins the real CA afterwards.
	noCheck := ""
	if scheme == "https" {
		noCheck = "--no-check-certificate "
	}
	debCmd := fmt.Sprintf("wget %s%s/nut/debian -O peanut.deb\nsudo dpkg -i peanut.deb\npeanut", noCheck, base)
	rpmCmd := fmt.Sprintf("wget %s%s/nut/redhat -O peanut.rpm\nsudo rpm -i peanut.rpm\npeanut", noCheck, base)
	armCmd := fmt.Sprintf("%s%s/nut/arm64 -O peanut.deb", noCheck, base)
	title := "Peanut Shell"
	if s.cfg.ShellNumber > 0 {
		title = fmt.Sprintf("Shell %d - %s", s.cfg.ShellNumber, s.cfg.ShellName)
	} else if s.cfg.ShellName != "" {
		title = s.cfg.ShellName
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	nutPortalTmpl.Execute(w, nutPortalData{
		Version:    s.cfg.Version(),
		ShellTitle: title,
		DebCmd:     debCmd,
		RpmCmd:     rpmCmd,
		ArmCmd:     armCmd,
	})
}
