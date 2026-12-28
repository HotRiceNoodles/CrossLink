package install

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/version"
)

// Dispatch is the shared front-end for the crosslink binary's one-shot
// modes. Both the community and the commercial main call it, so the
// behaviour cannot drift between the two builds:
//
//	-preflight [-preflight-json]   check the install-time configuration, exit
//	init [flags]                   interactive installer, exit
//	-version                       print what the binary is, exit
//	-healthcheck                   ask the server in this container for /livez, exit
//	tls-selfsign [flags]           mint a self-signed server certificate, exit
//	tls-check [flags]              report whether a certificate and key can be served, exit
//
// It returns false when args do not select one of these modes, and the caller
// proceeds to start the server. When it returns true the process is about to
// exit; it never returns after starting anything.
func Dispatch(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "-preflight", "--preflight":
		asJSON := false
		for _, a := range args[1:] {
			if a == "-preflight-json" || a == "--preflight-json" {
				asJSON = true
			}
		}
		PreflightCommand(os.Stdout, os.Stderr, asJSON)
		return true
	case "init":
		InitCommand(args[1:])
		return true
	case "-version", "--version":
		VersionCommand(os.Stdout)
		return true
	case "-healthcheck", "--healthcheck":
		os.Exit(HealthcheckCommand())
		return true
	case "tls-selfsign":
		os.Exit(selfSignCertCommand(args[1:], os.Stdout, os.Stderr))
		return true
	case "tls-check":
		os.Exit(tlsCheckCommand(args[1:], os.Stdout, os.Stderr))
		return true
	}
	return false
}

// VersionCommand prints what the binary is: the release version, the source
// revision and the build date injected at link time, with the platform and
// the toolchain. It needs no configuration, no database and no running server
// — in a container image without a shell it is the only way to answer "which
// build is this".
func VersionCommand(w io.Writer) {
	_, _ = fmt.Fprintf(w, "crosslink %s commit=%s built=%s %s/%s go=%s\n", // best-effort banner
		version.Version, version.Commit, version.Date, runtime.GOOS, runtime.GOARCH, runtime.Version())
}

// HealthcheckCommand is the probe for a container that has no shell: instead
// of `wget http://127.0.0.1:8080/livez` it asks the server already running in
// this container for /livez — process liveness, the endpoint a liveness probe
// must use — and exits 0 only on HTTP 200. The port comes from the
// configuration loaded without validation, as preflight loads it; no database
// connection is opened.
func HealthcheckCommand() int {
	port := 8080
	if cfg, err := config.LoadUnvalidated(""); err == nil && cfg != nil && cfg.Server.Port > 0 {
		port = cfg.Server.Port
	}
	return probeLivez(fmt.Sprintf("http://127.0.0.1:%d/livez", port), 3*time.Second)
}

// probeLivez returns 0 when url answers 200 within timeout, 1 otherwise.
func probeLivez(url string, timeout time.Duration) int {
	// No proxy from the environment: the server is this container's own.
	client := &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %s not serving: %v\n", url, err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: %s answered %s\n", url, resp.Status)
		return 1
	}
	return 0
}

// PreflightCommand loads the configuration, runs the install-time checks,
// writes the report and exits the process (0 pass, 1 fail). It loads WITHOUT
// the final Validate step so an invalid install-time field (a GM key of the
// wrong length, say) is reported on its own checklist line alongside every
// other problem — Validate would stop at the first. A config that cannot be
// PARSED at all is reported as a single failing check.
func PreflightCommand(stdout, stderr io.Writer, asJSON bool) {
	cfg, err := config.LoadUnvalidated("")
	if err != nil {
		cfg = nil
	}
	report := config.Preflight(cfg)
	if cfg == nil && err != nil && len(report.Checks) == 1 {
		report.Checks[0].Message = "configuration could not be loaded"
		report.Checks[0].Fix = err.Error()
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		fmt.Fprint(stderr, config.PreflightFormatText(report))
	}
	os.Exit(config.PreflightExit(report))
}

// InitCommand is the terminal front-end of `crosslink init`:
//
//	crosslink init [-out PATH] [-shape docker|bare] [-overwrite] [-non-interactive]
//
// Interactive use needs a TTY: an installer that cannot ask fails loudly
// rather than invent a master key nobody wrote down. For scripted installs,
// --non-interactive takes the answers from INIT_* environment variables and
// generates everything else. It writes one manifest and exits — nothing is
// started and no connection is opened.
func InitCommand(args []string) {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	out := fs.String("out", ".env", "manifest path to write, or '-' to stream it to stdout (for redirecting out of a container)")
	shape := fs.String("shape", "", "deployment shape: docker | bare (asked interactively when empty)")
	overwrite := fs.Bool("overwrite", false, "replace an existing manifest (it may hold the master key)")
	nonInteractive := fs.Bool("non-interactive", false, "do not prompt: read answers from INIT_* env vars, generate the rest")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}

	// Connection passwords belong to infrastructure the operator already
	// owns, so they are the only secrets the installer cannot generate.
	env := map[Field]string{
		FieldDeployment:    *shape,
		FieldDBPassword:    os.Getenv("INIT_DB_PASSWORD"),
		FieldRedisPassword: os.Getenv("INIT_REDIS_PASSWORD"),
		FieldAdminPassword: os.Getenv("INIT_ADMIN_PASSWORD"),
		FieldCurrency:      os.Getenv("INIT_BILLING_CURRENCY"),
		FieldCryptoMode:    os.Getenv("INIT_CRYPTO_MODE"),
	}

	var ask Ask
	if *nonInteractive {
		ask = AnswersFromEnv(env)
	} else {
		if !stdinIsTerminal(os.Stdin) {
			fmt.Fprintln(os.Stderr, "init: needs an interactive terminal (use a TTY, or pass --non-interactive with INIT_* env vars)")
			os.Exit(2)
		}
		ask = terminalAsker{env: env, in: bufio.NewReader(os.Stdin)}.ask
	}

	dep := Deployment(strings.ToLower(strings.TrimSpace(*shape)))
	if _, err := Run(ask, os.Stdout, *out, *overwrite, dep); err != nil {
		fmt.Fprintf(os.Stderr, "init: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// stdinIsTerminal reports whether f is a character device we can prompt on.
// Standard library only — the installer adds no dependency.
func stdinIsTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// terminalAsker prompts on stdin. An INIT_* value present in the environment
// becomes that prompt's default (Enter accepts it). One shared reader serves
// every prompt: a per-prompt bufio.Reader would swallow buffered lines.
// terminalAsker prompts on stderr, never stdout: with `init -out -` stdout IS the
// manifest, so a prompt printed there would corrupt the redirected file.
type terminalAsker struct {
	env map[Field]string
	in  *bufio.Reader
}

func (t terminalAsker) ask(field Field, prompt, def string, secret bool) (string, error) {
	if v := envAnswer(t.env, field, secret); v != "" {
		def = v
	}
	switch {
	case secret && def != "":
		// A password that came from the environment is never echoed.
		fmt.Fprintf(os.Stderr, "%s [from environment, Enter to accept]: ", prompt)
	case secret:
		fmt.Fprintf(os.Stderr, "%s (input is visible): ", prompt)
	case def != "":
		fmt.Fprintf(os.Stderr, "%s [%s]: ", prompt, def)
	default:
		fmt.Fprintf(os.Stderr, "%s: ", prompt)
	}
	line, err := t.in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return def, nil
	}
	return line, nil
}
