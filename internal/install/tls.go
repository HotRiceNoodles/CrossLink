package install

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The two files an offline package keeps in its tls/live directory: the chain
// the entry serves and the private key it serves it with. The package's
// scripts and the entry image's generated server block both go by these names.
const (
	CertChainFile = "fullchain.pem"
	CertKeyFile   = "privkey.pem"
)

// Exit codes of `crosslink tls-check`.
const (
	certCheckOK       = 0
	certCheckUnusable = 2
	certCheckNotValid = 3
)

// selfSignCertCommand is the terminal front-end of `crosslink tls-selfsign`:
//
//	crosslink tls-selfsign -hosts a,b [-days 3650] -out DIR [-overwrite]
//
// An offline installation has no certificate authority to turn to, so the
// gateway mints its own: one self-signed RSA server certificate covering the
// names the installation is reached by. No browser trusts it until the
// certificate is imported — that step is the operator's, and the installer's
// handover says so. DIR gets fullchain.pem (0644) and privkey.pem (0600,
// PKCS#8); an existing pair is never replaced without -overwrite. Nothing is
// started and no connection is opened. Exit: 0 written, 1 not written, 2 usage.
func selfSignCertCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tls-selfsign", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hosts := fs.String("hosts", "", "names to cover, comma-separated: domain names and IP addresses")
	days := fs.Int("days", 3650, "validity in days")
	out := fs.String("out", "", "directory to write fullchain.pem and privkey.pem into")
	overwrite := fs.Bool("overwrite", false, "replace an existing pair")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	names, err := parseHosts(*hosts)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "tls-selfsign: -hosts: %v\n", err)
		return 2
	case *out == "":
		_, _ = fmt.Fprintln(stderr, "tls-selfsign: -out is required")
		fs.Usage()
		return 2
	case *days <= 0:
		_, _ = fmt.Fprintln(stderr, "tls-selfsign: -days must be positive")
		return 2
	}
	leaf, err := SelfSign(names, *days, *out, *overwrite, time.Now())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "tls-selfsign: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "self-signed certificate for %s written to %s (valid until %s)\n",
		strings.Join(names, ", "), *out, leaf.NotAfter.Format(time.RFC3339))
	return 0
}

// SelfSign mints a self-signed RSA-2048 server certificate covering names and
// writes the pair into dir. It is a leaf only — not a CA, good for server
// authentication alone — so that trusting it grants nothing beyond reaching
// this installation. now is the issuance time; validity starts an hour
// earlier to tolerate clock skew between the host and its clients.
func SelfSign(names []string, days int, dir string, overwrite bool, now time.Time) (*x509.Certificate, error) {
	canonical, err := parseHosts(strings.Join(names, ","))
	if err != nil {
		return nil, err
	}
	if days <= 0 {
		return nil, errors.New("validity must be a positive number of days")
	}
	chainPath, keyPath := filepath.Join(dir, CertChainFile), filepath.Join(dir, CertKeyFile)
	chainExisted := false
	if !overwrite {
		for _, p := range []string{chainPath, keyPath} {
			if _, err := os.Stat(p); err == nil {
				return nil, fmt.Errorf("%s already exists — refusing to overwrite (use --overwrite to replace the pair)", p)
			}
		}
	}
	if _, err := os.Stat(chainPath); err == nil {
		chainExisted = true
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create directory: %w", err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	dns, ips := hostSANs(canonical)
	// 64 characters is the CommonName limit every parser honours; the names
	// themselves live on in full in the subject alternative names.
	cn := canonical[0]
	if len(cn) > 64 {
		cn = cn[:64]
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		DNSNames:              dns,
		IPAddresses:           ips,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(0, 0, days),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		SignatureAlgorithm:    x509.SHA256WithRSA,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode key: %w", err)
	}
	// The certificate goes first: a crash between the two writes leaves a
	// certificate without its key, which tls-check rejects — never a key
	// someone could mistake for the one the certificate was issued with.
	if err := writePEMFile(chainPath, &pem.Block{Type: "CERTIFICATE", Bytes: der}, 0o644); err != nil {
		return nil, err
	}
	if err := writePEMFile(keyPath, &pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}, 0o600); err != nil {
		if !chainExisted {
			_ = os.Remove(chainPath) // rollback of a half-written pair; reported error is the write's
		}
		return nil, err
	}
	return x509.ParseCertificate(der)
}

// CertReport is what `crosslink tls-check` prints: one JSON object and
// nothing else on stdout, so a shell script can read it with anything from jq
// to grep. It describes the certificate; no key material appears in it.
type CertReport struct {
	SubjectCN    string    `json:"subject_cn"`
	DNSNames     []string  `json:"dns_names"`
	IPAddresses  []string  `json:"ip_addresses"`
	NotBefore    time.Time `json:"not_before"`
	NotAfter     time.Time `json:"not_after"`
	DaysLeft     int       `json:"days_left"`
	SelfSigned   bool      `json:"self_signed"`
	KeyMatches   bool      `json:"key_matches"`
	ChainLen     int       `json:"chain_len"`
	MissingHosts []string  `json:"missing_hosts"`
	Problems     []string  `json:"problems"`
	Warnings     []string  `json:"warnings"`
	OK           bool      `json:"ok"`
}

func (r *CertReport) problem(format string, a ...any) {
	r.Problems = append(r.Problems, fmt.Sprintf(format, a...))
}

func (r *CertReport) warning(format string, a ...any) {
	r.Warnings = append(r.Warnings, fmt.Sprintf(format, a...))
}

// tlsCheckCommand is the terminal front-end of `crosslink tls-check`:
//
//	crosslink tls-check -cert FILE -key FILE [-hosts a,b]
//
// Exit 0 when the pair can be served now; 2 when it cannot — unreadable,
// encrypted key, key that belongs to another certificate, not a server
// certificate, a name it does not cover; 3 when the certificate is outside
// its validity. The package's installer and tls.sh run it before they let
// the entry near a certificate: nginx -t only checks that the files parse
// and the key matches, and would serve an expired certificate without a word.
func tlsCheckCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tls-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cert := fs.String("cert", "", "certificate chain, PEM, the server certificate first")
	key := fs.String("key", "", "the certificate's private key, PEM, unencrypted")
	hosts := fs.String("hosts", "", "names the certificate must cover, comma-separated")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cert == "" || *key == "" {
		_, _ = fmt.Fprintln(stderr, "tls-check: -cert and -key are required")
		fs.Usage()
		return 2
	}
	var names []string
	if *hosts != "" {
		parsed, err := parseHosts(*hosts)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "tls-check: -hosts: %v\n", err)
			return 2
		}
		names = parsed
	}
	report, code := CheckCert(*cert, *key, names, time.Now())
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)
	for _, p := range report.Problems {
		_, _ = fmt.Fprintf(stderr, "tls-check: %s\n", p)
	}
	for _, w := range report.Warnings {
		_, _ = fmt.Fprintf(stderr, "tls-check: warning: %s\n", w)
	}
	return code
}

// CheckCert reads a certificate chain and a private key and reports whether
// the pair can be served at now: the leaf parses, the key is its unencrypted
// private key, the certificate is a server certificate and inside its
// validity. hosts, when given, are names the certificate must cover. The
// chain is not verified against any trust store — that is the client's
// business, and for a self-signed pair there is no store to verify against.
func CheckCert(certPath, keyPath string, hosts []string, now time.Time) (CertReport, int) {
	r := CertReport{
		DNSNames:     []string{},
		IPAddresses:  []string{},
		MissingHosts: []string{},
		Problems:     []string{},
		Warnings:     []string{},
	}
	chain, err := readCertChain(certPath)
	if err != nil {
		r.problem("certificate: %v", err)
		return r, certCheckUnusable
	}
	// The certificate is described whatever becomes of the key: an operator
	// whose key file is missing still gets to see which certificate was found.
	leaf := chain[0]
	r.SubjectCN = leaf.Subject.CommonName
	r.DNSNames = leaf.DNSNames
	for _, ip := range leaf.IPAddresses {
		r.IPAddresses = append(r.IPAddresses, ip.String())
	}
	r.NotBefore, r.NotAfter = leaf.NotBefore, leaf.NotAfter
	r.DaysLeft = int(leaf.NotAfter.Sub(now).Hours() / 24)
	r.SelfSigned = bytes.Equal(leaf.RawSubject, leaf.RawIssuer) &&
		leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) == nil
	r.ChainLen = len(chain)

	key, err := readPrivateKey(keyPath)
	if err != nil {
		r.problem("private key: %v", err)
		return r, certCheckUnusable
	}
	leafDER := publicKeyDER(leaf.PublicKey)
	r.KeyMatches = leafDER != nil && bytes.Equal(leafDER, publicKeyDER(key.Public()))
	if !r.KeyMatches {
		r.problem("the private key does not match the certificate")
	}
	if leaf.IsCA {
		r.problem("the first certificate in the file is a CA certificate; the server certificate must come first")
	}
	if len(leaf.ExtKeyUsage) > 0 && !hasServerAuth(leaf.ExtKeyUsage) {
		r.problem("the certificate was not issued for server authentication (extended key usage: %v)", leaf.ExtKeyUsage)
	}
	notValid := false
	switch {
	case now.After(leaf.NotAfter):
		notValid = true
		r.problem("the certificate expired on %s", leaf.NotAfter.Format(time.RFC3339))
	case now.Before(leaf.NotBefore):
		notValid = true
		r.problem("the certificate is not valid before %s", leaf.NotBefore.Format(time.RFC3339))
	case now.AddDate(0, 0, 30).After(leaf.NotAfter):
		r.warning("the certificate expires on %s, in %d days", leaf.NotAfter.Format("2006-01-02"), r.DaysLeft)
	}
	// Out-of-order or unrelated certificates further down the chain do not
	// stop the entry from serving; clients fail to build the path to a root
	// they trust. Said as a warning: the pairing is sound, the file is not.
	for i := 0; i+1 < len(chain); i++ {
		if err := chain[i].CheckSignatureFrom(chain[i+1]); err != nil {
			r.warning("certificate %d in the chain is not signed by the one after it (check the order, and that the issuer's certificate is present)", i+1)
		}
	}
	if !r.SelfSigned && len(chain) == 1 {
		r.warning("the chain holds one certificate that is not self-signed; clients may not find the issuer's certificate unless it is appended")
	}
	for _, h := range hosts {
		if leaf.VerifyHostname(h) != nil {
			r.MissingHosts = append(r.MissingHosts, h)
		}
	}
	if len(r.MissingHosts) > 0 {
		r.problem("the certificate does not cover %s", strings.Join(r.MissingHosts, ", "))
	}

	r.OK = len(r.Problems) == 0
	switch {
	case notValid:
		return r, certCheckNotValid
	case !r.OK:
		return r, certCheckUnusable
	}
	return r, certCheckOK
}

// publicKeyDER is a public key in the form a certificate and a PKCS#8 file
// both carry it, or nil when it cannot be encoded.
func publicKeyDER(pub any) []byte {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil
	}
	return der
}

func hasServerAuth(usage []x509.ExtKeyUsage) bool {
	for _, u := range usage {
		if u == x509.ExtKeyUsageServerAuth || u == x509.ExtKeyUsageAny {
			return true
		}
	}
	return false
}

// readCertChain returns the certificates of a PEM file in file order. The
// first one is the one that gets served, so that is the one the checks look
// at. Only PEM: a DER, PKCS#12 or PKCS#7 file has no block to read.
func readCertChain(path string) ([]*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var chain []*x509.Certificate
	for rest := data; len(rest) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		chain = append(chain, c)
	}
	if len(chain) == 0 {
		return nil, fmt.Errorf("%s: no CERTIFICATE block (the chain must be PEM)", filepath.Base(path))
	}
	return chain, nil
}

// readPrivateKey returns the first private key in a PEM file, whatever of the
// three encodings it came in. An encrypted key is refused by name: nothing
// here can ask for a passphrase, and a script would only hang on one.
func readPrivateKey(path string) (crypto.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	base := filepath.Base(path)
	var block *pem.Block
	for rest := data; ; {
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, fmt.Errorf("%s: no private key block (the key must be PEM)", base)
		}
		if block.Type == "ENCRYPTED PRIVATE KEY" {
			return nil, fmt.Errorf("%s: the private key is encrypted — decrypt it first (passphrase-protected keys are not supported)", base)
		}
		if _, encrypted := block.Headers["DEK-Info"]; encrypted {
			return nil, fmt.Errorf("%s: the private key is encrypted — decrypt it first (passphrase-protected keys are not supported)", base)
		}
		if strings.HasSuffix(block.Type, "PRIVATE KEY") {
			break
		}
	}
	var key any
	switch block.Type {
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("%s: unsupported private key block %q", base, block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", base, err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s: not an RSA or EC private key", base)
	}
	return signer, nil
}

// parseHosts splits a comma- or space-separated list into canonical names:
// trimmed, lower-cased, without a trailing dot, de-duplicated, order kept.
// A name is an IP literal or a DNS name, optionally wildcarded at its
// leftmost label ("*.example.com"); a single label is accepted, since
// intranet machines are often reached by a bare hostname. Anything else —
// an internationalised name not in Punycode, a URL, a name with a port — is
// rejected by name. The list must hold at least one name: a certificate
// without a name in it is one no client will match.
func parseHosts(s string) ([]string, error) {
	var names []string
	seen := map[string]bool{}
	for _, h := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if h == "" || seen[h] {
			continue
		}
		if net.ParseIP(h) == nil && !isDNSName(h) {
			return nil, fmt.Errorf("%q is neither an IP address nor a domain name (internationalised names must be given in Punycode)", h)
		}
		seen[h] = true
		names = append(names, h)
	}
	if len(names) == 0 {
		return nil, errors.New("at least one host is required")
	}
	return names, nil
}

// isDNSName reports whether h is a host name a certificate can carry: labels
// of letters, digits and hyphens, not starting or ending on a hyphen.
func isDNSName(h string) bool {
	if len(h) > 253 {
		return false
	}
	h = strings.TrimPrefix(h, "*.")
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// hostSANs splits canonical names the way a certificate carries them: IP
// literals go into IP SANs, everything else into DNS SANs. A name put in the
// wrong kind of SAN is one no client will match.
func hostSANs(names []string) (dns []string, ips []net.IP) {
	for _, h := range names {
		if ip := net.ParseIP(h); ip != nil {
			ips = append(ips, ip)
		} else {
			dns = append(dns, h)
		}
	}
	return dns, ips
}

// writePEMFile writes block to path through a temp file and a rename, so a
// crash mid-write never leaves a truncated certificate or key behind. The
// mode is set before the rename: the file never exists under another mode.
func writePEMFile(path string, block *pem.Block, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".crosslink-tls-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // best effort: a no-op after a successful rename
	if err := pem.Encode(tmp, block); err != nil {
		_ = tmp.Close() // the encode error is the one worth reporting
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", filepath.Base(path), err)
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return fmt.Errorf("set permissions on %s: %w", filepath.Base(path), err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("place %s: %w", filepath.Base(path), err)
	}
	return nil
}
