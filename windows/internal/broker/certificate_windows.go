package broker

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DisplayCertificate looks after the machine certificate a VM's worker
// process needs before it serves the VM's display: without a fitting one it
// closes the display pipe on the first packet and logs nothing. Windows
// makes one only with the Hyper-V feature on. It secures nothing here (the
// pipe's access list does) and nothing is made to trust it.
type DisplayCertificate struct {
	Host CertHost
	mu   sync.Mutex
}

// CertHost is what DisplayCertificate asks of the host; MachineCerts is the
// real one.
type CertHost interface {
	// HostName is the DNS host name in full, not cut to NetBIOS' 15
	// characters.
	HostName() (string, error)
	// List lists the machine's personal certificates that have a key.
	List() ([]HostCertificate, error)
	// Make adds a display certificate for host.
	Make(host string) error
	// Delete removes a certificate of Make's and its key.
	Delete(HostCertificate) error
}

// HostCertificate is a certificate of the machine and the name of its key's
// container.
type HostCertificate struct {
	Raw       []byte
	Container string
	// NoKey: glov-broker made it, and its key is gone.
	NoKey bool
}

// certContainerPrefix starts the name of every key container glov-broker
// makes: how it knows its own certificates, which only administrators can
// add to the machine's store.
const certContainerPrefix = "glov-broker-display-"

func (c HostCertificate) ours() bool { return strings.HasPrefix(c.Container, certContainerPrefix) }

var (
	// oidDisplay marks the certificate a VM's worker process looks for, by
	// its value displayMark.
	oidDisplay  = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 62, 1, 1, 1}
	displayMark = []byte{2, 1, 4}
)

// certLife is how long a new certificate is valid, and certMargin how long
// one must still be when a VM is made.
const (
	certLife   = 10 * 365 * 24 * time.Hour
	certMargin = 30 * 24 * time.Hour
)

// fits reports whether a VM's display works with c on host.
func (c HostCertificate) fits(host string, now time.Time) bool {
	x, err := x509.ParseCertificate(c.Raw)
	return err == nil && !c.NoKey && strings.EqualFold(x.Subject.CommonName, host) &&
		!now.Before(x.NotBefore) && now.Add(certMargin).Before(x.NotAfter) &&
		slices.Contains(x.ExtKeyUsage, x509.ExtKeyUsageServerAuth) &&
		slices.ContainsFunc(x.Extensions, func(e pkix.Extension) bool {
			return e.Id.Equal(oidDisplay) && bytes.Equal(e.Value, displayMark)
		})
}

// Ensure makes the certificate unless a fitting one is there, Hyper-V's
// included, and removes those of glov-broker's that no longer fit.
func (d *DisplayCertificate) Ensure() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	host, err := d.Host.HostName()
	if err != nil {
		return err
	}
	certs, err := d.Host.List()
	if err != nil {
		return err
	}
	now := time.Now()
	if !slices.ContainsFunc(certs, func(c HostCertificate) bool { return c.fits(host, now) }) {
		if err := d.Host.Make(host); err != nil {
			return err
		}
		slog.Info("display certificate made")
	}
	for _, c := range certs {
		if c.ours() && !c.fits(host, now) {
			if err := d.Host.Delete(c); err != nil {
				slog.Warn("removing an old display certificate", "err", err)
			}
		}
	}
	return nil
}

// Remove deletes every certificate glov-broker made, for uninstall-broker.
func (d *DisplayCertificate) Remove() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	certs, err := d.Host.List()
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range certs {
		if c.ours() {
			errs = append(errs, d.Host.Delete(c))
		}
	}
	return errors.Join(errs...)
}

// MachineCerts is CertHost on this host's LocalMachine\My store.
type MachineCerts struct{}

var (
	advapi32 = windows.NewLazySystemDLL("advapi32.dll")
	crypt32  = windows.NewLazySystemDLL("crypt32.dll")

	procCryptGenKey       = advapi32.NewProc("CryptGenKey")
	procCryptDestroyKey   = advapi32.NewProc("CryptDestroyKey")
	procCryptSetProvParam = advapi32.NewProc("CryptSetProvParam")
	procCreateSelfSigned  = crypt32.NewProc("CertCreateSelfSignCertificate")
	procGetCertProperty   = crypt32.NewProc("CertGetCertificateContextProperty")
	procSetCertProperty   = crypt32.NewProc("CertSetCertificateContextProperty")
)

// Values of wincrypt.h that x/sys lacks.
const (
	schannelProvider     = "Microsoft RSA SChannel Cryptographic Provider"
	atKeyExchange        = 1
	ppKeysetSecDescr     = 8
	certKeyProvInfoProp  = 2
	certFriendlyNameProp = 11
)

// certKeySDDL lets the VMs' worker processes (S-1-5-83-0, NT VIRTUAL
// MACHINE\Virtual Machines) read the key, and SYSTEM and administrators
// manage it.
const certKeySDDL = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;S-1-5-83-0)"

// keyProvInfo is CRYPT_KEY_PROV_INFO.
type keyProvInfo struct {
	container, provider *uint16
	provType, flags     uint32
	params              uint32
	param               uintptr
	keySpec             uint32
}

func (MachineCerts) HostName() (string, error) {
	var buf [256]uint16
	n := uint32(len(buf))
	if err := windows.GetComputerNameEx(windows.ComputerNameDnsHostname, &buf[0], &n); err != nil {
		return "", fmt.Errorf("the host's name: %w", err)
	}
	return windows.UTF16ToString(buf[:n]), nil
}

func openMachineStore(flags uint32) (windows.Handle, error) {
	name, _ := windows.UTF16PtrFromString("MY")
	h, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM, 0, 0,
		windows.CERT_SYSTEM_STORE_LOCAL_MACHINE|windows.CERT_STORE_OPEN_EXISTING_FLAG|flags, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name) // CertOpenStore is a Go function: its uintptr keeps nothing alive
	if err != nil {
		return 0, fmt.Errorf("open the machine's certificate store: %w", err)
	}
	return h, nil
}

// each calls f with the store's certificates that have a key until f returns
// false.
func each(store windows.Handle, f func(*windows.CertContext, HostCertificate) bool) error {
	var c *windows.CertContext
	for {
		var err error
		// It frees the certificate it goes on from.
		if c, err = windows.CertEnumCertificatesInStore(store, c); err != nil {
			if errors.Is(err, syscall.Errno(windows.CRYPT_E_NOT_FOUND)) {
				return nil
			}
			return fmt.Errorf("list the machine's certificates: %w", err)
		}
		if name := keyContainer(c); name != "" && !f(c, HostCertificate{Raw: bytes.Clone(unsafe.Slice(c.EncodedCert, c.Length)), Container: name}) {
			return windows.CertFreeCertificateContext(c)
		}
	}
}

// keyContainer is the name of the container c's key is in, or "".
func keyContainer(c *windows.CertContext) string {
	var n uint32
	if r, _, _ := procGetCertProperty.Call(uintptr(unsafe.Pointer(c)), certKeyProvInfoProp, 0, uintptr(unsafe.Pointer(&n))); r == 0 || uintptr(n) < unsafe.Sizeof(keyProvInfo{}) {
		return ""
	}
	// The strings it points to lie behind it in the same buffer, which
	// holds pointers and so must be aligned.
	buf := make([]uint64, (n+7)/8)
	if r, _, _ := procGetCertProperty.Call(uintptr(unsafe.Pointer(c)), certKeyProvInfoProp, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r == 0 {
		return ""
	}
	return windows.UTF16PtrToString((*keyProvInfo)(unsafe.Pointer(&buf[0])).container)
}

func (MachineCerts) List() ([]HostCertificate, error) {
	store, err := openMachineStore(windows.CERT_STORE_READONLY_FLAG)
	if err != nil {
		return nil, err
	}
	defer windows.CertCloseStore(store, 0)
	var certs []HostCertificate
	err = each(store, func(_ *windows.CertContext, c HostCertificate) bool {
		c.NoKey = c.ours() && errors.Is(openKey(c.Container, 0), errNoKey)
		certs = append(certs, c)
		return true
	})
	return certs, err
}

// Make makes the certificate Hyper-V would, with its key in the CryptoAPI
// provider the VM's worker process uses it through; the key cannot be
// exported.
func (MachineCerts) Make(host string) (err error) {
	info := keyProvInfo{provType: windows.PROV_RSA_SCHANNEL, flags: windows.CRYPT_MACHINE_KEYSET, keySpec: atKeyExchange}
	name := certContainerPrefix + rand.Text()
	if info.container, err = windows.UTF16PtrFromString(name); err != nil {
		return err
	}
	if info.provider, err = windows.UTF16PtrFromString(schannelProvider); err != nil {
		return err
	}
	var prov windows.Handle
	if err := windows.CryptAcquireContext(&prov, info.container, info.provider, info.provType,
		windows.CRYPT_NEWKEYSET|windows.CRYPT_MACHINE_KEYSET|windows.CRYPT_SILENT); err != nil {
		return fmt.Errorf("make the display certificate's key container: %w", err)
	}
	defer func() {
		windows.CryptReleaseContext(prov, 0)
		if err != nil {
			deleteKey(name)
		}
	}()
	sd, err := windows.SecurityDescriptorFromString(certKeySDDL)
	if err != nil {
		return err
	}
	if r, _, err := procCryptSetProvParam.Call(uintptr(prov), ppKeysetSecDescr, uintptr(unsafe.Pointer(sd)), windows.DACL_SECURITY_INFORMATION); r == 0 {
		return fmt.Errorf("protect the display certificate's key: %w", err)
	}
	var key windows.Handle
	if r, _, err := procCryptGenKey.Call(uintptr(prov), atKeyExchange, 2048<<16, uintptr(unsafe.Pointer(&key))); r == 0 {
		return fmt.Errorf("make the display certificate's key: %w", err)
	}
	procCryptDestroyKey.Call(uintptr(key)) // the handle; the key stays in its container

	c, err := selfSigned(host, prov, &info)
	if err != nil {
		return err
	}
	defer windows.CertFreeCertificateContext(c)
	store, err := openMachineStore(0)
	if err != nil {
		return err
	}
	defer windows.CertCloseStore(store, 0)
	if err := windows.CertAddCertificateContextToStore(store, c, windows.CERT_STORE_ADD_NEW, nil); err != nil {
		return fmt.Errorf("add the display certificate: %w", err)
	}
	return nil
}

func blob(b []byte) windows.DataBlob { return windows.DataBlob{Size: uint32(len(b)), Data: &b[0]} }

// selfSigned signs a certificate for host with prov's key, which info names.
func selfSigned(host string, prov windows.Handle, info *keyProvInfo) (*windows.CertContext, error) {
	subject, err := asn1.Marshal(pkix.Name{CommonName: host}.ToRDNSequence())
	if err != nil {
		return nil, err
	}
	serverAuth, err := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 1}})
	if err != nil {
		return nil, err
	}
	keyUsage, err := asn1.Marshal(asn1.BitString{Bytes: []byte{0x30}, BitLength: 4}) // key and data encipherment
	if err != nil {
		return nil, err
	}
	var exts []windows.CertExtension
	for _, e := range []struct {
		oid   string
		value []byte
	}{{"2.5.29.15", keyUsage}, {"2.5.29.37", serverAuth}, {oidDisplay.String(), displayMark}} {
		oid, err := windows.BytePtrFromString(e.oid)
		if err != nil {
			return nil, err
		}
		exts = append(exts, windows.CertExtension{ObjId: oid, Value: windows.CryptObjidBlob(blob(e.value))})
	}
	extensions := struct {
		n uint32
		p *windows.CertExtension
	}{uint32(len(exts)), &exts[0]}
	sha256RSA, err := windows.BytePtrFromString("1.2.840.113549.1.1.11")
	if err != nil {
		return nil, err
	}
	alg := windows.CryptAlgorithmIdentifier{ObjId: sha256RSA}
	name := blob(subject)
	from, to := systemtime(time.Now().Add(-24*time.Hour)), systemtime(time.Now().Add(certLife))
	r, _, err := procCreateSelfSigned.Call(uintptr(prov), uintptr(unsafe.Pointer(&name)), 0, uintptr(unsafe.Pointer(info)),
		uintptr(unsafe.Pointer(&alg)), uintptr(unsafe.Pointer(&from)), uintptr(unsafe.Pointer(&to)), uintptr(unsafe.Pointer(&extensions)))
	if r == 0 {
		return nil, fmt.Errorf("sign the display certificate: %w", err)
	}
	c := *(**windows.CertContext)(unsafe.Pointer(&r))
	// Only for people looking at the store.
	if friendly, err := windows.UTF16FromString("glov VM display"); err == nil {
		b := windows.DataBlob{Size: uint32(len(friendly) * 2), Data: (*byte)(unsafe.Pointer(&friendly[0]))}
		procSetCertProperty.Call(r, certFriendlyNameProp, 0, uintptr(unsafe.Pointer(&b)))
	}
	return c, nil
}

func systemtime(t time.Time) windows.Systemtime {
	t = t.UTC()
	return windows.Systemtime{Year: uint16(t.Year()), Month: uint16(t.Month()), Day: uint16(t.Day()),
		Hour: uint16(t.Hour()), Minute: uint16(t.Minute()), Second: uint16(t.Second())}
}

func (MachineCerts) Delete(c HostCertificate) error {
	if !c.ours() {
		return errors.New("not a certificate glov-broker made")
	}
	// The key goes first: without its certificate nothing would find it.
	if err := deleteKey(c.Container); err != nil && !errors.Is(err, errNoKey) {
		return fmt.Errorf("remove the display certificate's key: %w", err)
	}
	store, err := openMachineStore(0)
	if err != nil {
		return err
	}
	defer windows.CertCloseStore(store, 0)
	var derr error
	err = each(store, func(ctx *windows.CertContext, have HostCertificate) bool {
		if have.Container != c.Container {
			return true
		}
		// It frees the context it is given, also when it fails.
		derr = windows.CertDeleteCertificateFromStore(windows.CertDuplicateCertificateContext(ctx))
		return false
	})
	if err := errors.Join(err, derr); err != nil {
		return fmt.Errorf("remove the display certificate: %w", err)
	}
	return nil
}

// errNoKey is openKey's error for a container that does not exist.
var errNoKey = syscall.Errno(windows.NTE_BAD_KEYSET)

func deleteKey(container string) error { return openKey(container, windows.CRYPT_DELETEKEYSET) }

// openKey finds a key container, or with CRYPT_DELETEKEYSET deletes it.
func openKey(container string, flags uint32) error {
	name, err := windows.UTF16PtrFromString(container)
	if err != nil {
		return err
	}
	provider, err := windows.UTF16PtrFromString(schannelProvider)
	if err != nil {
		return err
	}
	var prov windows.Handle
	if err := windows.CryptAcquireContext(&prov, name, provider, windows.PROV_RSA_SCHANNEL,
		flags|windows.CRYPT_MACHINE_KEYSET|windows.CRYPT_SILENT); err != nil {
		return err
	}
	if flags&windows.CRYPT_DELETEKEYSET == 0 { // which leaves no handle
		return windows.CryptReleaseContext(prov, 0)
	}
	return nil
}
