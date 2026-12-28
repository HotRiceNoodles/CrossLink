package install

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// A fixed issuance time for the tests that look at validity.
var issued = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

// Names come out canonical whatever the operator typed, in the order given,
// and only names a certificate can carry are accepted.
func TestParseHosts(t *testing.T) {
	got, err := parseHosts(" Crosslink.Example.COM, 192.168.1.10 crosslink.example.com 2001:db8::1 localhost.")
	want := []string{"crosslink.example.com", "192.168.1.10", "2001:db8::1", "localhost"}
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, bad := range []string{"", " , ,", "https://example.com", "example.com:443", "user@host", "bad_name",
		"-leading.example", "trailing-.example", "a..example", "中文.example", "a." + strings.Repeat("b", 64) + ".com",
		"[::1]", "*"} {
		if _, err := parseHosts(bad); err == nil {
			t.Errorf("%q was accepted, want an error", bad)
		}
	}
	for _, good := range []string{"*.example.com", "intranet", "xn--fsq.example"} {
		if _, err := parseHosts(good); err != nil {
			t.Errorf("%q was rejected: %v", good, err)
		}
	}
}

// The pair is one a server can present and a client can match: a leaf for
// server authentication only, every name in its SAN of the right kind,
// signed with SHA-256, written as the two files under their modes.
func TestSelfSign_WritesServeablePair(t *testing.T) {
	dir := t.TempDir()
	leaf, err := SelfSign([]string{"Crosslink.Example.com", "192.168.1.10", "localhost"}, 365, dir, false, issued)
	if err != nil {
		t.Fatal(err)
	}
	if leaf.Subject.CommonName != "crosslink.example.com" {
		t.Errorf("CN is %q, want the first name given", leaf.Subject.CommonName)
	}
	if !reflect.DeepEqual(leaf.DNSNames, []string{"crosslink.example.com", "localhost"}) {
		t.Errorf("DNS SANs are %q", leaf.DNSNames)
	}
	if len(leaf.IPAddresses) != 1 || leaf.IPAddresses[0].String() != "192.168.1.10" {
		t.Errorf("IP SANs are %v, want the address as a 4-byte IP", leaf.IPAddresses)
	}
	if !leaf.NotBefore.Equal(issued.Add(-time.Hour)) || !leaf.NotAfter.Equal(issued.AddDate(0, 0, 365)) {
		t.Errorf("validity is %s – %s", leaf.NotBefore, leaf.NotAfter)
	}
	if leaf.IsCA || !leaf.BasicConstraintsValid || leaf.SignatureAlgorithm != x509.SHA256WithRSA {
		t.Errorf("not a self-signed leaf: IsCA=%v BasicConstraintsValid=%v sig=%s",
			leaf.IsCA, leaf.BasicConstraintsValid, leaf.SignatureAlgorithm)
	}
	if !reflect.DeepEqual(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) ||
		leaf.KeyUsage != x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment {
		t.Errorf("usages are ext=%v key=%d", leaf.ExtKeyUsage, leaf.KeyUsage)
	}
	if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
		t.Errorf("the certificate does not carry a valid signature by its own key: %v", err)
	}
	if bits := leaf.PublicKey.(*rsa.PublicKey).N.BitLen(); bits != 2048 {
		t.Errorf("key is %d bits, want 2048", bits)
	}

	var names []string
	if err := filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			names = append(names, info.Name())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{CertChainFile, CertKeyFile}) {
		t.Fatalf("directory holds %v, want exactly the pair and no temp file left behind", names)
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, CertKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("key block is %v, want a PKCS#8 PRIVATE KEY block", block)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey := key.(*rsa.PrivateKey)
	if rsaKey.N.Cmp(leaf.PublicKey.(*rsa.PublicKey).N) != 0 {
		t.Error("the key on disk is not the certificate's key")
	}
	if runtime.GOOS != "windows" {
		for name, want := range map[string]os.FileMode{CertChainFile: 0o644, CertKeyFile: 0o600} {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if perm := info.Mode().Perm(); perm != want {
				t.Errorf("%s has mode %o, want %o", name, perm, want)
			}
		}
	}
}

// A pair already in the directory is never replaced behind the operator's
// back — clients that learned to trust the old certificate would be locked
// out — until -overwrite says to.
func TestSelfSign_RefusesToOverwrite(t *testing.T) {
	dir := t.TempDir()
	if _, err := SelfSign([]string{"first.example"}, 30, dir, false, issued); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, CertChainFile))
	if err != nil {
		t.Fatal(err)
	}
	_, err = SelfSign([]string{"second.example"}, 30, dir, false, issued)
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("overwriting without -overwrite gave %v, want a refusal", err)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, CertChainFile)); string(after) != string(before) {
		t.Error("the refused call changed the certificate on disk")
	}
	leaf, err := SelfSign([]string{"second.example"}, 30, dir, true, issued)
	if err != nil {
		t.Fatal(err)
	}
	if leaf.Subject.CommonName != "second.example" {
		t.Errorf("-overwrite left CN %q", leaf.Subject.CommonName)
	}

	half := t.TempDir()
	if err := os.WriteFile(filepath.Join(half, CertKeyFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SelfSign([]string{"third.example"}, 30, half, false, issued); err == nil {
		t.Error("a lone key file did not stop the call; the pair must be replaced whole or not at all")
	}
}

func TestSelfSign_RejectsBadInput(t *testing.T) {
	if _, err := SelfSign(nil, 30, t.TempDir(), false, issued); err == nil {
		t.Error("no names was accepted")
	}
	if _, err := SelfSign([]string{"https://example.com"}, 30, t.TempDir(), false, issued); err == nil {
		t.Error("a URL was accepted as a name")
	}
	if _, err := SelfSign([]string{"example.com"}, 0, t.TempDir(), false, issued); err == nil {
		t.Error("a validity of zero days was accepted")
	}
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SelfSign([]string{"example.com"}, 30, filepath.Join(notDir, "live"), false, issued); err == nil {
		t.Error("writing under a file was accepted")
	}
}

func TestSelfSignCertCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "live")
	var out, errOut strings.Builder
	if code := selfSignCertCommand([]string{"-hosts", "box, 10.0.0.5", "-out", dir}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr:\n%s", code, errOut.String())
	}
	for _, want := range []string{"box, 10.0.0.5", dir, "valid until "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, out.String())
		}
	}
	if errOut.Len() != 0 {
		t.Errorf("a successful call wrote to stderr:\n%s", errOut.String())
	}
	for _, args := range [][]string{
		{},
		{"-hosts", "box"},
		{"-hosts", "https://box", "-out", dir},
		{"-hosts", "box", "-out", dir, "-days", "0"},
		{"-hosts", "box", "-out", dir, "-no-such-flag"},
	} {
		before := out.String()
		if code := selfSignCertCommand(args, &out, &errOut); code != 2 {
			t.Errorf("%q exited %d, want 2 (usage)", args, code)
		}
		if out.String() != before {
			t.Errorf("%q wrote to stdout on a usage error:\n%s", args, out.String()[len(before):])
		}
	}
	out.Reset()
	if code := selfSignCertCommand([]string{"-hosts", "box", "-out", dir}, &out, &errOut); code != 1 {
		t.Errorf("writing onto the existing pair exited %d, want 1", code)
	}
	if out.Len() != 0 || !strings.Contains(errOut.String(), "refusing to overwrite") {
		t.Errorf("the refusal was not reported on stderr: out=%q err=%q", out.String(), errOut.String())
	}
}

// testCA mints a certificate authority for the chain tests.
func testCA(t *testing.T, name string) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             issued.Add(-time.Hour),
		NotAfter:              issued.AddDate(1, 0, 0),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// testLeaf mints a server certificate for names, signed by ca and valid for
// 90 days from issued.
func testLeaf(t *testing.T, ca *x509.Certificate, caKey *rsa.PrivateKey, names ...string) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	dns, ips := hostSANs(names)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: names[0]},
		DNSNames:              dns,
		IPAddresses:           ips,
		NotBefore:             issued.Add(-time.Hour),
		NotAfter:              issued.AddDate(0, 0, 90),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func writeBlocks(t *testing.T, path string, blocks ...*pem.Block) {
	t.Helper()
	var buf bytes.Buffer
	for _, b := range blocks {
		if err := pem.Encode(&buf, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func pemBlock(cert *x509.Certificate) *pem.Block {
	return &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}
}

func pkcs8(t *testing.T, key *rsa.PrivateKey) *pem.Block {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &pem.Block{Type: "PRIVATE KEY", Bytes: der}
}

// lacks returns the first wanted substring that appears in none of parts.
func lacks(parts []string, wants ...string) string {
	for _, w := range wants {
		found := false
		for _, p := range parts {
			if strings.Contains(p, w) {
				found = true
				break
			}
		}
		if !found {
			return w
		}
	}
	return ""
}

// Every way a pair can be unusable is told apart, with an exit code that
// lets a script tell "fix the files" from "renew the certificate".
func TestCheckCert(t *testing.T) {
	ca, caKey := testCA(t, "Test CA")
	otherCA, _ := testCA(t, "Other CA")
	leaf, leafKey := testLeaf(t, ca, caKey, "box.example", "10.0.0.5", "*.wild.example")
	_, otherKey := testLeaf(t, ca, caKey, "other.example")
	pkcs1DER := x509.MarshalPKCS1PrivateKey(leafKey)

	dir := t.TempDir()
	write := func(name string, blocks ...*pem.Block) string {
		path := filepath.Join(dir, name)
		writeBlocks(t, path, blocks...)
		return path
	}
	derPath := filepath.Join(dir, "der.pem")
	if err := os.WriteFile(derPath, leaf.Raw, 0o600); err != nil {
		t.Fatal(err)
	}
	goodKey := write("good.key", pkcs8(t, leafKey))
	pkcs1Key := write("pkcs1.key", &pem.Block{Type: "RSA PRIVATE KEY", Bytes: pkcs1DER})
	cases := []struct {
		name     string
		certPath string
		keyPath  string
		hosts    []string
		now      time.Time
		code     int
		problems []string
		warnings []string
		check    func(t *testing.T, r CertReport)
	}{
		{name: "serveable", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)), keyPath: goodKey,
			code: certCheckOK, now: issued, check: func(t *testing.T, r CertReport) {
				if !r.OK || !r.KeyMatches || r.SelfSigned || r.ChainLen != 2 {
					t.Errorf("OK=%v KeyMatches=%v SelfSigned=%v ChainLen=%d", r.OK, r.KeyMatches, r.SelfSigned, r.ChainLen)
				}
				if r.SubjectCN != "box.example" || !reflect.DeepEqual(r.DNSNames, []string{"box.example", "*.wild.example"}) ||
					!reflect.DeepEqual(r.IPAddresses, []string{"10.0.0.5"}) || r.DaysLeft != 90 {
					t.Errorf("report describes %q %q %q days=%d", r.SubjectCN, r.DNSNames, r.IPAddresses, r.DaysLeft)
				}
			}},
		{name: "PKCS#1 key, names covered incl. one wildcard label", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)),
			keyPath: pkcs1Key, hosts: []string{"box.example", "10.0.0.5", "sub.wild.example"}, code: certCheckOK, now: issued},
		{name: "names not covered", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)), keyPath: goodKey,
			hosts: []string{"box2.example", "a.b.wild.example", "10.0.0.6"}, code: certCheckUnusable, now: issued,
			problems: []string{"does not cover box2.example, a.b.wild.example, 10.0.0.6"},
			check: func(t *testing.T, r CertReport) {
				if len(r.MissingHosts) != 3 {
					t.Errorf("MissingHosts is %q", r.MissingHosts)
				}
			}},
		{name: "key of another certificate", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)),
			keyPath: write("other.key", pkcs8(t, otherKey)), code: certCheckUnusable, now: issued, problems: []string{"does not match"}},
		{name: "expired", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)), keyPath: goodKey,
			now: issued.AddDate(0, 0, 100), code: certCheckNotValid, problems: []string{"expired"}},
		{name: "not valid yet", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)), keyPath: goodKey,
			now: issued.Add(-2 * time.Hour), code: certCheckNotValid, problems: []string{"not valid before"}},
		{name: "expiring soon", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)), keyPath: goodKey,
			now: issued.AddDate(0, 0, 70), code: certCheckOK, warnings: []string{"expires"}},
		{name: "encrypted key, traditional encoding", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)),
			keyPath: write("dek.key", &pem.Block{Type: "RSA PRIVATE KEY", Headers: map[string]string{"DEK-Info": "AES-256-CBC,00112233"}, Bytes: pkcs1DER}),
			code:    certCheckUnusable, now: issued, problems: []string{"encrypted"}},
		{name: "encrypted key, PKCS#8", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)),
			keyPath: write("enc.key", &pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: pkcs1DER}),
			code:    certCheckUnusable, now: issued, problems: []string{"encrypted"}},
		{name: "certificate not PEM", certPath: derPath, keyPath: goodKey,
			code: certCheckUnusable, now: issued, problems: []string{"no CERTIFICATE block"}},
		{name: "certificate file missing", certPath: filepath.Join(dir, "absent.pem"), keyPath: goodKey,
			code: certCheckUnusable, now: issued, problems: []string{"certificate:"}},
		{name: "key file missing", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)), keyPath: filepath.Join(dir, "absent.key"),
			code: certCheckUnusable, now: issued, problems: []string{"private key:"}},
		{name: "key is not a key", certPath: write("ok.pem", pemBlock(leaf), pemBlock(ca)), keyPath: write("text.key", &pem.Block{Type: "NOTE", Bytes: []byte("hello")}),
			code: certCheckUnusable, now: issued, problems: []string{"no private key block"}},
		{name: "CA certificate first", certPath: write("cafirst.pem", pemBlock(ca), pemBlock(leaf)), keyPath: goodKey,
			code: certCheckUnusable, now: issued, problems: []string{"CA certificate"}},
		{name: "issuer missing from the chain", certPath: write("leafonly.pem", pemBlock(leaf)), keyPath: goodKey,
			code: certCheckOK, now: issued, warnings: []string{"issuer's certificate"}},
		{name: "unrelated certificate after the leaf", certPath: write("badorder.pem", pemBlock(leaf), pemBlock(otherCA)), keyPath: goodKey,
			code: certCheckOK, now: issued, warnings: []string{"not signed by the one after it"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, code := CheckCert(c.certPath, c.keyPath, c.hosts, c.now)
			if code != c.code {
				t.Errorf("exit %d, want %d; problems %q", code, c.code, r.Problems)
			}
			if (code == certCheckOK) != r.OK {
				t.Errorf("OK=%v but exit is %d", r.OK, code)
			}
			if w := lacks(r.Problems, c.problems...); w != "" {
				t.Errorf("no problem mentions %q: %q", w, r.Problems)
			}
			if w := lacks(r.Warnings, c.warnings...); w != "" {
				t.Errorf("no warning mentions %q: %q", w, r.Warnings)
			}
			if c.check != nil {
				c.check(t, r)
			}
		})
	}
}

// A client that has put the certificate in its trust store connects without
// complaint, by IP and by name: this is the whole of the import the
// installer's handover asks the operator to do. (CheckSignatureFrom would
// refuse this certificate as its own issuer — it is not a CA — so the test
// goes through the TLS stack, the way a real client does.)
func TestSelfSign_TlsClientTrustingItConnects(t *testing.T) {
	dir := t.TempDir()
	leaf, err := SelfSign([]string{"localhost", "127.0.0.1"}, 30, dir, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	chainPEM, err := os.ReadFile(filepath.Join(dir, CertChainFile))
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, CertKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "ok")
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	client := srv.Client()
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12}
	if _, err := client.Get(srv.URL); err != nil {
		t.Fatalf("a client trusting the certificate could not connect: %v", err)
	}
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: x509.NewCertPool(), MinVersion: tls.VersionTLS12}
	if _, err := client.Get(srv.URL); err == nil {
		t.Fatal("a client that does not trust the certificate connected anyway")
	}
}

// A pair from SelfSign is, by construction, one CheckCert passes — the two
// commands are used back to back by the package's scripts.
func TestCheckCert_SelfSignedPair(t *testing.T) {
	dir := t.TempDir()
	if _, err := SelfSign([]string{"box", "10.0.0.5"}, 3650, dir, false, issued); err != nil {
		t.Fatal(err)
	}
	r, code := CheckCert(filepath.Join(dir, CertChainFile), filepath.Join(dir, CertKeyFile), []string{"box", "10.0.0.5"}, issued)
	if code != certCheckOK || !r.OK || !r.SelfSigned || !r.KeyMatches || r.ChainLen != 1 {
		t.Fatalf("exit %d, report %+v", code, r)
	}
	if len(r.Problems) != 0 || len(r.Warnings) != 0 || len(r.MissingHosts) != 0 || r.DaysLeft != 3650 {
		t.Errorf("problems %q warnings %q missing %q days %d", r.Problems, r.Warnings, r.MissingHosts, r.DaysLeft)
	}
	if r, code := CheckCert(filepath.Join(dir, CertChainFile), filepath.Join(dir, CertKeyFile), []string{"other"}, issued); code != certCheckUnusable || !reflect.DeepEqual(r.MissingHosts, []string{"other"}) {
		t.Errorf("a name the pair does not cover gave exit %d, missing %q", code, r.MissingHosts)
	}
}

// The command's stdout is the report and nothing but the report, whatever
// the exit code: the scripts pipe it straight into a JSON reader.
func TestTlsCheckCommand(t *testing.T) {
	dir := t.TempDir()
	if _, err := SelfSign([]string{"box"}, 3650, dir, false, issued); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, CertChainFile), filepath.Join(dir, CertKeyFile)
	for _, c := range []struct {
		name      string
		args      []string
		code      int
		notOK     bool
		stderrHas string
	}{
		{name: "pass", args: []string{"-cert", certPath, "-key", keyPath, "-hosts", "box"}, code: certCheckOK},
		{name: "name not covered", args: []string{"-cert", certPath, "-key", keyPath, "-hosts", "other"}, code: certCheckUnusable,
			notOK: true, stderrHas: "does not cover other"},
		{name: "unreadable", args: []string{"-cert", certPath, "-key", filepath.Join(dir, "absent")}, code: certCheckUnusable,
			notOK: true, stderrHas: "private key:"},
	} {
		var out, errOut strings.Builder
		code := tlsCheckCommand(c.args, &out, &errOut)
		if code != c.code {
			t.Errorf("%s: exit %d, want %d", c.name, code, c.code)
		}
		dec := json.NewDecoder(strings.NewReader(out.String()))
		var r CertReport
		if err := dec.Decode(&r); err != nil {
			t.Errorf("%s: stdout is not JSON: %v\n%s", c.name, err, out.String())
			continue
		}
		if _, err := dec.Token(); err != io.EOF {
			t.Errorf("%s: stdout holds more than one JSON value:\n%s", c.name, out.String())
		}
		if r.OK == c.notOK || r.SubjectCN != "box" {
			t.Errorf("%s: report is %+v", c.name, r)
		}
		if !strings.Contains(errOut.String(), c.stderrHas) {
			t.Errorf("%s: stderr lacks %q:\n%s", c.name, c.stderrHas, errOut.String())
		}
		if strings.Contains(out.String()+errOut.String(), "PRIVATE KEY") {
			t.Errorf("%s: a PEM key block leaked into the output", c.name)
		}
	}
	for _, args := range [][]string{{}, {"-cert", certPath}, {"-cert", certPath, "-key", keyPath, "-hosts", "https://box"},
		{"-cert", certPath, "-key", keyPath, "-no-such-flag"}} {
		var out, errOut strings.Builder
		if code := tlsCheckCommand(args, &out, &errOut); code != 2 {
			t.Errorf("%q exited %d, want 2 (usage)", args, code)
		}
		if out.Len() != 0 {
			t.Errorf("%q wrote to stdout on a usage error:\n%s", args, out.String())
		}
	}
}
