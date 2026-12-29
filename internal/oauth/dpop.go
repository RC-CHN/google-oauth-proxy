package oauth

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"time"
)

// DPoPJWK is the persisted JSON Web Key for the P-256 DPoP device key.
type DPoPJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

func b64url(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

func b64urlDecode(encoded string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(encoded)
}

func coordinateBytes(v *big.Int) []byte {
	buf := make([]byte, 32)
	v.FillBytes(buf)
	return buf
}

func decodeCoordinate(encoded string) (*big.Int, error) {
	raw, err := b64urlDecode(encoded)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > 32 {
		return nil, NewError("invalid_grant", "Failed to reconstruct DPoP private key.")
	}
	return new(big.Int).SetBytes(raw), nil
}

// GenerateDPoPKey creates a fresh P-256 keypair for a sign-in session.
func GenerateDPoPKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// ExportDPoPJWK serializes a P-256 private key into the stored JWK shape.
func ExportDPoPJWK(key *ecdsa.PrivateKey) DPoPJWK {
	return DPoPJWK{
		Kty: "EC",
		Crv: "P-256",
		X:   b64url(coordinateBytes(key.PublicKey.X)),
		Y:   b64url(coordinateBytes(key.PublicKey.Y)),
		D:   b64url(coordinateBytes(key.D)),
	}
}

// LoadDPoPJWK reconstructs a P-256 private key from stored JWK material.
func LoadDPoPJWK(jwk DPoPJWK) (*ecdsa.PrivateKey, error) {
	if jwk.Kty != "EC" || jwk.Crv != "P-256" {
		return nil, NewError("invalid_grant", "Invalid stored DPoP key material.")
	}
	x, err := decodeCoordinate(jwk.X)
	if err != nil {
		return nil, err
	}
	y, err := decodeCoordinate(jwk.Y)
	if err != nil {
		return nil, err
	}
	d, err := decodeCoordinate(jwk.D)
	if err != nil {
		return nil, err
	}
	curve := elliptic.P256()
	if d.Sign() <= 0 {
		return nil, NewError("invalid_grant", "Failed to reconstruct DPoP private key.")
	}
	// Validate the private scalar range and public point via crypto/ecdh instead of
	// the deprecated low-level elliptic.Curve helpers.
	dBytes := coordinateBytes(d)
	ecdhKey, err := ecdh.P256().NewPrivateKey(dBytes)
	if err != nil {
		return nil, NewError("invalid_grant", "Failed to reconstruct DPoP private key.")
	}
	pubUncompressed := ecdhKey.PublicKey().Bytes()
	if len(pubUncompressed) != 65 || pubUncompressed[0] != 0x04 {
		return nil, NewError("invalid_grant", "Failed to reconstruct DPoP private key.")
	}
	expectedX := coordinateBytes(x)
	expectedY := coordinateBytes(y)
	if !bytes.Equal(pubUncompressed[1:33], expectedX) || !bytes.Equal(pubUncompressed[33:65], expectedY) {
		return nil, NewError("invalid_grant", "Failed to reconstruct DPoP private key.")
	}
	return &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y},
		D:         d,
	}, nil
}

// BuildDPoPProof creates an RFC 9449 DPoP ES256 proof JWT with a raw
// IEEE-P1363 R||S signature. Empty nonce omits the nonce claim.
func BuildDPoPProof(key *ecdsa.PrivateKey, jti, htu, htm, nonce string, clockSkewSeconds float64) (string, error) {
	if key == nil {
		return "", NewError("invalid_grant", "DPoP private key is missing.")
	}
	header := map[string]any{
		"typ": "dpop+jwt",
		"alg": "ES256",
		"jwk": map[string]any{
			"kty": "EC",
			"crv": "P-256",
			"x":   b64url(coordinateBytes(key.PublicKey.X)),
			"y":   b64url(coordinateBytes(key.PublicKey.Y)),
		},
	}
	payload := map[string]any{
		"jti": jti,
		"htm": htm,
		"htu": htu,
		"iat": time.Now().Add(time.Duration(clockSkewSeconds * float64(time.Second))).Unix(),
	}
	if nonce != "" {
		payload["nonce"] = nonce
	}
	// encoding/json sorts map keys alphabetically, matching the reference proof shape.
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	headerB64 := b64url(headerJSON)
	payloadB64 := b64url(payloadJSON)
	signingInput := headerB64 + "." + payloadB64

	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	rawSig := make([]byte, 64)
	r.FillBytes(rawSig[:32])
	s.FillBytes(rawSig[32:])
	return signingInput + "." + b64url(rawSig), nil
}
