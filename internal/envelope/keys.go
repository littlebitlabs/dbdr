package envelope

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"runtime"
)

// minRSABits is the smallest RSA key accepted: the smallest that
// SP 800-131A allows for key transport.
const minRSABits = 2048

// PublicKey is a key a file can be encrypted to: RSA or EC P-256.
// Exactly one of the two fields is set.
type PublicKey struct {
	rsa *rsa.PublicKey
	ec  *ecdh.PublicKey
	id  string
}

// PrivateKey is a key that decrypts what was encrypted to its public
// half.
type PrivateKey struct {
	rsa *rsa.PrivateKey
	ec  *ecdh.PrivateKey
	id  string
}

// ID names the key: the SHA-256 of its public half in SPKI DER form, in
// hex. "openssl pkey -pubin -in k.pub -outform DER | sha256sum" prints
// the same.
func (k *PublicKey) ID() string { return k.id }

// ID is the id of the key's public half.
func (k *PrivateKey) ID() string { return k.id }

func newPublicKey(pub any) (*PublicKey, error) {
	k := &PublicKey{}
	switch p := pub.(type) {
	case *rsa.PublicKey:
		if p.N.BitLen() < minRSABits {
			return nil, fmt.Errorf("the RSA key has %d bits; at least %d are needed", p.N.BitLen(), minRSABits)
		}
		k.rsa = p
	case *ecdsa.PublicKey:
		if p.Curve != elliptic.P256() {
			return nil, fmt.Errorf("the EC key is on curve %s; only P-256 is supported", p.Curve.Params().Name)
		}
		ec, err := p.ECDH()
		if err != nil {
			return nil, err
		}
		k.ec = ec
	default:
		return nil, errors.New("the key is neither RSA nor EC P-256")
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)
	k.id = hex.EncodeToString(sum[:])
	return k, nil
}

// readPEM returns the one key block of a PEM file.
func readPEM(path string) (*pem.Block, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var found *pem.Block
	for {
		var b *pem.Block
		if b, data = pem.Decode(data); b == nil {
			break
		}
		if b.Type == "EC PARAMETERS" { // openssl ecparam writes it before the key
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("%s holds more than one PEM block; put each key in a file of its own", path)
		}
		found = b
	}
	if found == nil {
		return nil, fmt.Errorf("%s holds no key in PEM form", path)
	}
	return found, nil
}

// LoadPublicKey reads the public key in the PEM file at path. A private
// key is refused: whoever encrypts must not hold what decrypts.
func LoadPublicKey(path string) (*PublicKey, error) {
	b, err := readPEM(path)
	if err != nil {
		return nil, err
	}
	var pub any
	switch b.Type {
	case "PUBLIC KEY":
		pub, err = x509.ParsePKIXPublicKey(b.Bytes)
	case "RSA PUBLIC KEY":
		pub, err = x509.ParsePKCS1PublicKey(b.Bytes)
	case "PRIVATE KEY", "EC PRIVATE KEY", "RSA PRIVATE KEY", "ENCRYPTED PRIVATE KEY":
		return nil, fmt.Errorf("%s holds a private key. Encrypting needs the public key only, and the host that takes the dump should not hold the private one: write the public key out with \"openssl pkey -in <private key> -pubout\"", path)
	default:
		return nil, fmt.Errorf("%s holds a PEM block of type %q, not a public key", path, b.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: cannot read the public key: %w", path, err)
	}
	k, err := newPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return k, nil
}

// LoadPrivateKey reads the private key in the PEM file at path. A file
// that group or others can read is refused, as a password file is.
func LoadPrivateKey(path string) (*PrivateKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by group or others (mode %04o); make it private, e.g. chmod 600", path, info.Mode().Perm())
	}
	b, err := readPEM(path)
	if err != nil {
		return nil, err
	}
	var priv any
	switch b.Type {
	case "PRIVATE KEY":
		priv, err = x509.ParsePKCS8PrivateKey(b.Bytes)
	case "EC PRIVATE KEY":
		priv, err = x509.ParseECPrivateKey(b.Bytes)
	case "RSA PRIVATE KEY":
		if b.Headers["DEK-Info"] != "" {
			return nil, passphraseError(path)
		}
		priv, err = x509.ParsePKCS1PrivateKey(b.Bytes)
	case "ENCRYPTED PRIVATE KEY":
		return nil, passphraseError(path)
	case "PUBLIC KEY", "RSA PUBLIC KEY":
		return nil, fmt.Errorf("%s holds a public key; decrypting needs the private one", path)
	default:
		return nil, fmt.Errorf("%s holds a PEM block of type %q, not a private key", path, b.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: cannot read the private key: %w", path, err)
	}

	k := &PrivateKey{}
	var pub *PublicKey
	switch p := priv.(type) {
	case *rsa.PrivateKey:
		k.rsa = p
		pub, err = newPublicKey(&p.PublicKey)
	case *ecdsa.PrivateKey:
		if pub, err = newPublicKey(&p.PublicKey); err == nil {
			k.ec, err = p.ECDH()
		}
	default:
		err = errors.New("the key is neither RSA nor EC P-256")
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	k.id = pub.id
	return k, nil
}

func passphraseError(path string) error {
	return fmt.Errorf("%s is protected by a passphrase, which dbdr cannot ask for. Write an unprotected copy to a private file on the host that restores (\"openssl pkey -in %s -out <file>\") and delete it afterwards", path, path)
}
