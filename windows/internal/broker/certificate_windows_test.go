package broker

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/akunzai/glov/windows/internal/winsec"
)

// longHost is over NetBIOS' 15 characters.
const longHost = "a-host-with-a-long-name"

// fakeCerts keeps the machine's certificates in memory.
type fakeCerts struct {
	host  string
	certs []HostCertificate
	made  int
}

func (f *fakeCerts) HostName() (string, error)        { return f.host, nil }
func (f *fakeCerts) List() ([]HostCertificate, error) { return slices.Clone(f.certs), nil }
func (f *fakeCerts) Make(host string) error {
	f.made++
	f.certs = append(f.certs, HostCertificate{Raw: rawCert(host, nil), Container: certContainerPrefix + rand.Text()})
	return nil
}
func (f *fakeCerts) Delete(c HostCertificate) error {
	f.certs = slices.DeleteFunc(f.certs, func(have HostCertificate) bool { return have.Container == c.Container })
	return nil
}

func (f *fakeCerts) containers() (names []string) {
	for _, c := range f.certs {
		names = append(names, c.Container)
	}
	return names
}

// rawCert is a display certificate for host, changed by edit.
func rawCert(host string, edit func(*x509.Certificate)) []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	c := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		ExtKeyUsage:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 62, 1, 1, 1}, Value: []byte{2, 1, 4}}},
	}
	if edit != nil {
		edit(c)
	}
	raw, err := x509.CreateCertificate(rand.Reader, c, c, key.Public(), key)
	if err != nil {
		panic(err)
	}
	return raw
}

func TestDisplayCertificateIsMadeOnce(t *testing.T) {
	f := &fakeCerts{host: longHost, certs: []HostCertificate{
		{Raw: rawCert(longHost, func(c *x509.Certificate) { c.ExtraExtensions = nil }), Container: "a web server's"},
		{Raw: []byte("not a certificate"), Container: "broken"},
	}}
	d := &DisplayCertificate{Host: f}
	for range 2 {
		if err := d.Ensure(); err != nil {
			t.Fatal(err)
		}
	}
	if f.made != 1 || len(f.certs) != 3 {
		t.Errorf("made %d, now %v", f.made, f.containers())
	}
}

func TestDisplayCertificateOfHyperVIsReused(t *testing.T) {
	f := &fakeCerts{host: longHost, certs: []HostCertificate{{Raw: rawCert(longHost, nil), Container: "Hyper-V's"}}}
	d := &DisplayCertificate{Host: f}
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if f.made != 0 {
		t.Error("another certificate was made")
	}
	if err := d.Remove(); err != nil {
		t.Fatal(err)
	}
	if len(f.certs) != 1 {
		t.Error("uninstalling removed a certificate glov-broker did not make")
	}
}

func TestDisplayCertificateIsReplacedOnceItNoLongerFits(t *testing.T) {
	for name, edit := range map[string]func(*x509.Certificate){
		"host renamed":   func(c *x509.Certificate) { c.Subject.CommonName = "old-name" },
		"truncated name": func(c *x509.Certificate) { c.Subject.CommonName = longHost[:15] },
		"expired":        func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) },
		"expires soon":   func(c *x509.Certificate) { c.NotAfter = time.Now().AddDate(0, 0, 3) },
		"not for a server": func(c *x509.Certificate) {
			c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		},
	} {
		t.Run(name, func(t *testing.T) {
			raw := rawCert(longHost, edit)
			f := &fakeCerts{host: longHost, certs: []HostCertificate{
				{Raw: raw, Container: "Hyper-V's"}, {Raw: raw, Container: certContainerPrefix + "old"}}}
			if err := (&DisplayCertificate{Host: f}).Ensure(); err != nil {
				t.Fatal(err)
			}
			got := f.containers()
			if f.made != 1 || len(got) != 2 || got[0] != "Hyper-V's" || got[1] == certContainerPrefix+"old" {
				t.Errorf("made %d, now %v", f.made, got)
			}
		})
	}
}

func TestDisplayCertificateNameIgnoresCase(t *testing.T) {
	f := &fakeCerts{host: "Mixed-Case-Host", certs: []HostCertificate{{Raw: rawCert("mixed-case-host", nil), Container: "c"}}}
	if err := (&DisplayCertificate{Host: f}).Ensure(); err != nil || f.made != 0 {
		t.Errorf("made %d, err %v", f.made, err)
	}
}

// The real store: its own certificate, made and removed again.
func TestMachineCertificateRoundTrip(t *testing.T) {
	if !winsec.Elevated() {
		t.Skip("the machine's certificate store needs an elevated caller")
	}
	var m MachineCerts
	host := "glov-test-" + rand.Text()
	find := func() (HostCertificate, bool) {
		t.Helper()
		certs, err := m.List()
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(certs, func(c HostCertificate) bool { return c.fits(host, time.Now()) })
		if i < 0 {
			return HostCertificate{}, false
		}
		return certs[i], true
	}
	if err := m.Make(host); err != nil {
		t.Fatal(err)
	}
	c, ok := find()
	if !ok || !c.ours() {
		t.Fatalf("the certificate made is not found as glov-broker's: %q", c.Container)
	}
	if err := deleteKey(c.Container); err != nil {
		t.Fatal(err)
	}
	if _, ok := find(); ok {
		t.Error("a certificate without its key still fits")
	}
	if err := m.Delete(c); err != nil {
		t.Fatal(err)
	}
	certs, err := m.List()
	if err != nil || slices.ContainsFunc(certs, func(have HostCertificate) bool { return have.Container == c.Container }) {
		t.Errorf("the certificate outlived Delete (%v)", err)
	}
	if err := m.Make(host); err != nil {
		t.Fatal(err)
	}
	if c, ok = find(); !ok {
		t.Fatal("the second certificate is not found")
	}
	if err := m.Delete(c); err != nil {
		t.Fatal(err)
	}
	if err := openKey(c.Container, 0); !errors.Is(err, errNoKey) {
		t.Errorf("the key outlived Delete: %v", err)
	}
}
