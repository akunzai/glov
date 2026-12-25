package rdp

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"crypto/rc4"
	"crypto/sha1"
	"fmt"
	"math/big"
	"slices"
)

// security is standard RDP security with 128-bit RC4 (MS-RDPBCGR 5.3), the
// only kind a VM's display speaks. It keeps nothing secret and proves
// nothing: the pipe's access list does. So what the server signs is not
// checked.
type security struct {
	mac      []byte
	enc, dec *direction
}

// direction is one direction's RC4 stream, whose key changes every
// rekeyEvery packets.
type direction struct {
	first, key []byte
	c          *rc4.Cipher
	n          int
}

const rekeyEvery = 4096

var (
	pad36 = bytes.Repeat([]byte{0x36}, 40)
	pad5c = bytes.Repeat([]byte{0x5c}, 48)
)

func newDirection(key []byte) *direction {
	return &direction{first: key, key: key, c: stream(key)}
}

func stream(key []byte) *rc4.Cipher {
	c, err := rc4.NewCipher(key)
	if err != nil {
		panic(err) // every key is 16 bytes
	}
	return c
}

// xor encrypts or decrypts the next packet in place.
func (d *direction) xor(p []byte) {
	if d.n == rekeyEvery {
		s := sha1.Sum(slices.Concat(d.first, pad36, d.key))
		k := md5.Sum(slices.Concat(d.first, pad5c, s[:]))
		d.key = make([]byte, len(k))
		stream(k[:]).XORKeyStream(d.key, k[:])
		d.c, d.n = stream(d.key), 0
	}
	d.c.XORKeyStream(p, p)
	d.n++
}

// seal signs and encrypts the next packet to the server.
func (s *security) seal(p []byte) []byte {
	h := sha1.Sum(slices.Concat(s.mac, pad36, le.AppendUint32(nil, uint32(len(p))), p))
	sig := md5.Sum(slices.Concat(s.mac, pad5c, h[:]))
	out := append(sig[:8:8], p...)
	s.enc.xor(out[8:])
	return out
}

// keys derives the session keys (MS-RDPBCGR 5.3.5.1), as the client has them.
func keys(client, server []byte) *security {
	salted := func(secret []byte, label string) []byte {
		h := sha1.Sum(slices.Concat([]byte(label), secret, client, server))
		k := md5.Sum(slices.Concat(secret, h[:]))
		return k[:]
	}
	expand := func(secret []byte, a, b, c string) []byte {
		return slices.Concat(salted(secret, a), salted(secret, b), salted(secret, c))
	}
	final := func(k []byte) []byte {
		h := md5.Sum(slices.Concat(k, client, server))
		return h[:]
	}
	blob := expand(expand(slices.Concat(client[:24], server[:24]), "A", "BB", "CCC"), "X", "YY", "ZZZ")
	return &security{mac: blob[:16], dec: newDirection(final(blob[16:32])), enc: newDirection(final(blob[32:48]))}
}

const randomLen = 32

// exchange makes the session keys from the server's random and certificate,
// and returns the client's random encrypted for the server.
func exchange(random, cert []byte) (*security, []byte, error) {
	if len(random) != randomLen {
		return nil, nil, fmt.Errorf("%w: a server random of %d bytes", errMalformed, len(random))
	}
	mod, exp, size, err := publicKey(cert)
	if err != nil {
		return nil, nil, err
	}
	client := make([]byte, randomLen)
	rand.Read(client)
	m := slices.Clone(client)
	slices.Reverse(m) // RDP's numbers are little-endian
	x := new(big.Int).Exp(new(big.Int).SetBytes(m), exp, mod).FillBytes(make([]byte, size))
	slices.Reverse(x)
	return keys(client, random), x, nil
}

// publicKey reads the RSA key of a proprietary certificate (MS-RDPBCGR
// 2.2.1.4.3.1.1); size is its length in bytes with the padding.
func publicKey(cert []byte) (mod, exp *big.Int, size int, err error) {
	r := &reader{b: cert}
	version, _, _ := r.le32(), r.le32(), r.le32()
	blobType, blobLen := r.le16(), r.le16()
	r = &reader{b: r.take(blobLen), short: r.short}
	magic := r.le32()
	size = int(r.le32())
	r.take(8) // the key's length in bits, and in bytes that can be encrypted
	exp = new(big.Int).SetUint64(uint64(r.le32()))
	key := slices.Clone(r.take(size))
	slices.Reverse(key)
	mod = new(big.Int).SetBytes(key)
	const rsa1 = 0x31415352
	if r.short || version&0x7fffffff != 1 || blobType != 6 || magic != rsa1 || mod.BitLen() < 512 || mod.BitLen() > 4096 {
		return nil, nil, 0, fmt.Errorf("%w: the server's certificate", errMalformed)
	}
	return mod, exp, size, nil
}
