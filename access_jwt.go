package main

// Cloudflare Access JWT validation.
//
// When the dashboard is reached through fib.hegel.xyz.ci, Cloudflare
// Access has already authenticated Liu and injects a signed
// Cf-Access-Jwt-Assertion header. A valid assertion skips the Basic
// Auth prompt (no double login); direct requests to the public
// Railway domain carry no valid assertion and still need Basic Auth.
// The header alone is never trusted: signature (RS256 against the
// team's JWKS), issuer, audience and expiry are all verified.

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

func cfAccessTeam() string {
	if v := os.Getenv("CF_ACCESS_TEAM"); v != "" {
		return v
	}
	return "liujunyuan"
}

func cfAccessAUD() string {
	if v := os.Getenv("CF_ACCESS_AUD"); v != "" {
		return v
	}
	// Application AUD tag of the fib.hegel.xyz.ci Access app
	// (not a secret; visible in the Access login redirect).
	return "caea47d0086aef4bcc281848617a3b5589ebb338613007aeca8ffddff30c9f15"
}

func cfAccessCertsURL() string {
	if v := os.Getenv("CF_ACCESS_CERTS_URL"); v != "" {
		return v
	}
	return "https://" + cfAccessTeam() +
		".cloudflareaccess.com/cdn-cgi/access/certs"
}

type jwksCache struct {
	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

var cfJWKS jwksCache

func (c *jwksCache) key(kid string) (*rsa.PublicKey, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k, ok := c.keys[kid]; ok && time.Since(c.fetchedAt) < time.Hour {
		return k, nil
	}
	if time.Since(c.fetchedAt) < time.Minute && c.keys != nil {
		if k, ok := c.keys[kid]; ok {
			return k, nil
		}
		return nil, fmt.Errorf("unknown kid %q", kid)
	}
	resp, err := http.Get(cfAccessCertsURL()) //nolint:bodyclose
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range doc.Keys {
		if k.Kty != "RSA" {
			continue
		}
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		e := 0
		for _, b := range eb {
			e = e<<8 | int(b)
		}
		keys[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(nb),
			E: e,
		}
	}
	c.keys = keys
	c.fetchedAt = time.Now()
	k, ok := keys[kid]
	if !ok {
		return nil, fmt.Errorf("unknown kid %q", kid)
	}
	return k, nil
}

// validAccessJWT reports whether the request carries a genuine,
// unexpired Cloudflare Access assertion for this application.
func validAccessJWT(r *http.Request) bool {
	tok := r.Header.Get("Cf-Access-Jwt-Assertion")
	if tok == "" {
		return false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &header) != nil ||
		header.Alg != "RS256" || header.Kid == "" {
		return false
	}
	var claims struct {
		Iss string          `json:"iss"`
		Aud json.RawMessage `json:"aud"`
		Exp int64           `json:"exp"`
		Nbf int64           `json:"nbf"`
	}
	cb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(cb, &claims) != nil {
		return false
	}
	now := time.Now().Unix()
	if claims.Exp <= now || (claims.Nbf > 0 && claims.Nbf > now+60) {
		return false
	}
	if claims.Iss != "https://"+cfAccessTeam()+".cloudflareaccess.com" {
		return false
	}
	audOK := false
	var audStr string
	var audList []string
	if json.Unmarshal(claims.Aud, &audStr) == nil {
		audOK = audStr == cfAccessAUD()
	} else if json.Unmarshal(claims.Aud, &audList) == nil {
		for _, a := range audList {
			if a == cfAccessAUD() {
				audOK = true
			}
		}
	}
	if !audOK {
		return false
	}
	key, err := cfJWKS.key(header.Kid)
	if err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) == nil
}
