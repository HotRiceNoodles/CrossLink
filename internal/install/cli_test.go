package install

import (
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/version"
)

// `-version` names the three values injected at link time plus the platform,
// on a single line: the binary alone answers "which build is this".
func TestVersionCommand_ReportsBuild(t *testing.T) {
	ver, commit, date := version.Version, version.Commit, version.Date
	defer func() { version.Version, version.Commit, version.Date = ver, commit, date }()
	version.Version, version.Commit, version.Date = "v9.8.7", "abc123def456", "2026-12-08T00:00:00Z"

	var out strings.Builder
	VersionCommand(&out)
	got := out.String()
	for _, want := range []string{"crosslink v9.8.7", "commit=abc123def456", "built=2026-12-08T00:00:00Z",
		runtime.GOOS + "/" + runtime.GOARCH, "go=" + runtime.Version()} {
		if !strings.Contains(got, want) {
			t.Fatalf("version output lacks %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "\n"); n != 1 {
		t.Fatalf("one line expected, got %d newlines:\n%s", n, got)
	}
}

// The probe is a liveness check: 200 passes, any other status or no answer
// at all fails.
func TestProbeLivez(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/livez" {
			t.Errorf("probe asked for %s, want /livez", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()

	if code := probeLivez(srv.URL+"/livez", 2*time.Second); code != 0 {
		t.Fatalf("200 answered %d, want 0", code)
	}
	for status = 301; status <= 599; status += 100 {
		if code := probeLivez(srv.URL+"/livez", 2*time.Second); code != 1 {
			t.Fatalf("%d answered %d, want 1", status, code)
		}
	}
	srv.Close()
	if code := probeLivez(srv.URL+"/livez", 2*time.Second); code != 1 {
		t.Fatalf("no server answered %d, want 1", code)
	}
}

// The command resolves the port the way the server does (CL_SERVER_PORT
// through the configuration), so a deployment that moves the port gets a
// probe that still finds it.
func TestHealthcheckCommand_UsesConfiguredPort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close() // best-effort listener close
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Listener, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer srv.Close()

	t.Setenv("CL_SERVER_PORT", strconv.Itoa(port))
	if code := HealthcheckCommand(); code != 0 {
		t.Fatalf("server on the configured port answered %d, want 0", code)
	}
	t.Setenv("CL_SERVER_PORT", strconv.Itoa(port+1))
	if code := HealthcheckCommand(); code != 1 {
		t.Fatalf("nothing on the configured port answered %d, want 1", code)
	}
}
