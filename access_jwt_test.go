package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestValidAccessJWT(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	jwks := fmt.Sprintf(`{"keys":[{"kid":"test1","kty":"RSA","n":%q,"e":%q}]}`,
		b64(priv.PublicKey.N.Bytes()),
		b64(big.NewInt(int64(priv.PublicKey.E)).Bytes()))
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, jwks)
		}))
	defer srv.Close()
	t.Setenv("CF_ACCESS_CERTS_URL", srv.URL)
	t.Setenv("CF_ACCESS_TEAM", "liujunyuan")
	cfJWKS = jwksCache{}

	sign := func(claims map[string]any) string {
		h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "test1"})
		c, _ := json.Marshal(claims)
		msg := b64(h) + "." + b64(c)
		d := sha256.Sum256([]byte(msg))
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, d[:])
		if err != nil {
			t.Fatal(err)
		}
		return msg + "." + b64(sig)
	}
	good := map[string]any{
		"iss": "https://liujunyuan.cloudflareaccess.com",
		"aud": cfAccessAUD(),
		"exp": time.Now().Unix() + 3600,
	}
	req := func(tok string) *http.Request {
		r := httptest.NewRequest("GET", "/fib.html", nil)
		if tok != "" {
			r.Header.Set("Cf-Access-Jwt-Assertion", tok)
		}
		return r
	}
	if !validAccessJWT(req(sign(good))) {
		t.Error("valid token rejected")
	}
	if validAccessJWT(req("")) {
		t.Error("missing token accepted")
	}
	if validAccessJWT(req(sign(good) + "x")) {
		t.Error("tampered token accepted")
	}
	expired := map[string]any{
		"iss": "https://liujunyuan.cloudflareaccess.com",
		"aud": cfAccessAUD(),
		"exp": time.Now().Unix() - 10,
	}
	if validAccessJWT(req(sign(expired))) {
		t.Error("expired token accepted")
	}
	wrongAud := map[string]any{
		"iss": "https://liujunyuan.cloudflareaccess.com",
		"aud": "deadbeef",
		"exp": time.Now().Unix() + 3600,
	}
	if validAccessJWT(req(sign(wrongAud))) {
		t.Error("wrong-aud token accepted")
	}
}
