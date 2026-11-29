package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	_ "crypto/sha256"
	_ "crypto/sha512"
)

// minRSABits is the smallest RSA key taken.
const minRSABits = 2048

func constantEqual(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// algorithm is one accepted JWS algorithm. Only asymmetric ones are here: none and the
// HMAC ones (HS256 and so on) are refused, as an HMAC "signature" could be made by
// anyone who knows what it's checked with.
type algorithm struct {
	name string
	// kty and crv are the key type, and curve if any, it needs.
	kty, crv string
	hash     crypto.Hash
	verify   func(key any, signed, sig []byte) error
}

var algs = map[string]algorithm{}

func init() {
	for _, a := range []algorithm{
		rsaAlg("RS256", crypto.SHA256, false), rsaAlg("RS384", crypto.SHA384, false), rsaAlg("RS512", crypto.SHA512, false),
		rsaAlg("PS256", crypto.SHA256, true), rsaAlg("PS384", crypto.SHA384, true), rsaAlg("PS512", crypto.SHA512, true),
		ecAlg("ES256", "P-256", crypto.SHA256), ecAlg("ES384", "P-384", crypto.SHA384), ecAlg("ES512", "P-521", crypto.SHA512),
		{name: "EdDSA", kty: "OKP", crv: "Ed25519", verify: func(key any, signed, sig []byte) error {
			k, ok := key.(ed25519.PublicKey)
			if !ok || !ed25519.Verify(k, signed, sig) {
				return errors.New("the signature doesn't match")
			}
			return nil
		}},
	} {
		algs[a.name] = a
	}
}

func digest(h crypto.Hash, b []byte) []byte {
	d := h.New()
	d.Write(b)
	return d.Sum(nil)
}

func rsaAlg(name string, h crypto.Hash, pss bool) algorithm {
	return algorithm{name: name, kty: "RSA", hash: h, verify: func(key any, signed, sig []byte) error {
		k, ok := key.(*rsa.PublicKey)
		if !ok {
			return errors.New("the key isn't an RSA key")
		}
		var err error
		if pss {
			err = rsa.VerifyPSS(k, h, digest(h, signed), sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		} else {
			err = rsa.VerifyPKCS1v15(k, h, digest(h, signed), sig)
		}
		if err != nil {
			return errors.New("the signature doesn't match")
		}
		return nil
	}}
}

func ecAlg(name, crv string, h crypto.Hash) algorithm {
	return algorithm{name: name, kty: "EC", crv: crv, hash: h, verify: func(key any, signed, sig []byte) error {
		k, ok := key.(*ecdsa.PublicKey)
		if !ok {
			return errors.New("the key isn't an EC key")
		}
		// JWS gives R and S side by side, each the curve's size.
		size := (k.Curve.Params().BitSize + 7) / 8
		if len(sig) != 2*size {
			return errors.New("the signature is the wrong size")
		}
		r := new(big.Int).SetBytes(sig[:size])
		s := new(big.Int).SetBytes(sig[size:])
		if !ecdsa.Verify(k, digest(h, signed), r, s) {
			return errors.New("the signature doesn't match")
		}
		return nil
	}}
}

// publicKey is one of the provider's keys.
type publicKey struct {
	kid, kty, crv, alg string
	key                any
}

// fits says whether the key may check a token signed with alg.
func (k publicKey) fits(a algorithm) bool {
	return k.kty == a.kty && k.crv == a.crv && (k.alg == "" || k.alg == a.name)
}

func b64(field, s string) ([]byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) == 0 {
		return nil, fmt.Errorf("%s can't be read", field)
	}
	return b, nil
}

// parseJWK reads one key of a JWK set. Keys for anything but signing are refused.
func parseJWK(raw json.RawMessage) (publicKey, error) {
	var j struct {
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		Use string `json:"use"`
		Alg string `json:"alg"`
		Crv string `json:"crv"`
		N   string `json:"n"`
		E   string `json:"e"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		return publicKey{}, err
	}
	if j.Use != "" && j.Use != "sig" {
		return publicKey{}, errors.New("not a signing key")
	}
	k := publicKey{kid: j.Kid, kty: j.Kty, alg: j.Alg}
	switch j.Kty {
	case "RSA":
		n, err := b64("n", j.N)
		if err != nil {
			return k, err
		}
		e, err := b64("e", j.E)
		if err != nil {
			return k, err
		}
		if len(e) > 4 {
			return k, errors.New("e is too big")
		}
		exp := int(new(big.Int).SetBytes(e).Int64())
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
		if pub.N.BitLen() < minRSABits || exp < 3 || exp%2 == 0 {
			return k, errors.New("the RSA key is too weak")
		}
		k.key = pub
	case "EC":
		var curve elliptic.Curve
		switch j.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return k, fmt.Errorf("curve %q isn't used", j.Crv)
		}
		x, err := b64("x", j.X)
		if err != nil {
			return k, err
		}
		y, err := b64("y", j.Y)
		if err != nil {
			return k, err
		}
		size := (curve.Params().BitSize + 7) / 8
		if len(x) != size || len(y) != size {
			return k, errors.New("the EC key's coordinates are the wrong size")
		}
		point := append([]byte{4}, append(x, y...)...)
		// This also checks the point is on the curve.
		pub, err := ecdsa.ParseUncompressedPublicKey(curve, point)
		if err != nil {
			return k, err
		}
		k.crv, k.key = j.Crv, pub
	case "OKP":
		if j.Crv != "Ed25519" {
			return k, fmt.Errorf("curve %q isn't used", j.Crv)
		}
		x, err := b64("x", j.X)
		if err != nil {
			return k, err
		}
		if len(x) != ed25519.PublicKeySize {
			return k, errors.New("the Ed25519 key is the wrong size")
		}
		k.crv, k.key = j.Crv, ed25519.PublicKey(x)
	default:
		return k, fmt.Errorf("key type %q isn't used", j.Kty)
	}
	return k, nil
}
