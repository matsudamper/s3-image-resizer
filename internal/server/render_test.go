package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	stdimage "image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
	"github.com/matsudamper/s3-image-resizer/internal/auth"
	"github.com/matsudamper/s3-image-resizer/internal/config"
	"github.com/matsudamper/s3-image-resizer/internal/image"
	"github.com/matsudamper/s3-image-resizer/internal/storage"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const (
	testAudience       = "test-audience"
	testMaxSourceBytes = 64 * 1024
	renderBodyPath     = "/v1/render/body?shortSide=600&maxLongSide=600&quality=60"
)

func TestMain(m *testing.M) {
	image.Startup(1)
	code := m.Run()
	image.Shutdown()
	os.Exit(code)
}

type renderFixture struct {
	url   string
	token string

	mu             sync.Mutex
	storageMethods []string
}

func newRenderFixture(t *testing.T, objects map[string][]byte) *renderFixture {
	t.Helper()
	fixture := &renderFixture{}

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signingKey, err := jwk.FromRaw(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := signingKey.Set(jwk.KeyIDKey, "test"); err != nil {
		t.Fatal(err)
	}
	if err := signingKey.Set(jwk.AlgorithmKey, jwa.RS256); err != nil {
		t.Fatal(err)
	}
	publicKey, err := signingKey.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	keySet := jwk.NewSet()
	if err := keySet.AddKey(publicKey); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	t.Cleanup(upstream.Close)
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": upstream.URL + "/jwks"})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(keySet)
	})
	mux.HandleFunc("POST /sts", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprintf(w, `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>id</AccessKeyId><SecretAccessKey>secret</SecretAccessKey><SessionToken>session</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("/s3/", func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		fixture.storageMethods = append(fixture.storageMethods, r.Method)
		fixture.mu.Unlock()
		object, ok := objects[strings.TrimPrefix(r.URL.Path, "/s3/")]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		_, _ = w.Write(object)
	})

	token, err := jwt.NewBuilder().
		Issuer(upstream.URL).
		Audience([]string{testAudience}).
		Expiration(time.Now().Add(time.Minute)).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jwt.Sign(token, jwt.WithKey(jwa.RS256, signingKey))
	if err != nil {
		t.Fatal(err)
	}
	fixture.token = string(signed)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	verifier, err := auth.NewVerifier(ctx, upstream.URL, testAudience, upstream.Client())
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewClient(storage.Options{
		STSEndpoint:        upstream.URL + "/sts",
		STSRoleARN:         "arn:aws:iam::000000000000:role/image",
		STSRoleSessionName: "test",
		STSDurationSeconds: 900,
		S3Endpoint:         upstream.URL + "/s3",
		S3Region:           "us-east-1",
		S3PathStyleAccess:  true,
	})
	cfg := config.Config{
		MaxSourceBytes:  testMaxSourceBytes,
		MaxSourcePixels: 4_000_000,
		MaxConcurrency:  1,
		RequestTimeout:  10 * time.Second,
	}
	handler := New(cfg, verifier, store, slog.New(slog.DiscardHandler)).Handler()
	// 本番と同じく otelhttp が ResponseWriter を包んだ状態で確かめる
	server := httptest.NewServer(otelhttp.NewHandler(handler, "http.server"))
	t.Cleanup(server.Close)
	fixture.url = server.URL
	return fixture
}

func (f *renderFixture) post(t *testing.T, path, token string, body io.Reader) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.url+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	responseBody, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, responseBody
}

func encodePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, stdimage.NewRGBA(stdimage.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func assertWebP(t *testing.T, status int, header http.Header, body []byte, width, height int) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := header.Get("Content-Type"); got != "image/webp" {
		t.Fatalf("content type %q", got)
	}
	rendered, err := vips.NewImageFromBuffer(body)
	if err != nil {
		t.Fatal(err)
	}
	defer rendered.Close()
	if rendered.Format() != vips.ImageTypeWEBP || rendered.Width() != width || rendered.Height() != height {
		t.Fatalf("format=%v size=%dx%d", rendered.Format(), rendered.Width(), rendered.Height())
	}
}

func TestRenderBody(t *testing.T) {
	fixture := newRenderFixture(t, nil)

	t.Run("本文の画像を縮小して返し、ストレージを使わない", func(t *testing.T) {
		status, header, body := fixture.post(t, renderBodyPath, fixture.token, bytes.NewReader(encodePNG(t, 1200, 800)))
		assertWebP(t, status, header, body, 600, 400)
		if len(fixture.storageMethods) != 0 {
			t.Fatalf("storage called: %v", fixture.storageMethods)
		}
	})

	oversized := make([]byte, testMaxSourceBytes+1)
	cases := map[string]struct {
		path  string
		token string
		body  io.Reader
		want  int
	}{
		"JWT が無い":       {renderBodyPath, "", bytes.NewReader(encodePNG(t, 1, 1)), http.StatusUnauthorized},
		"JWT が不正":       {renderBodyPath, "invalid", bytes.NewReader(encodePNG(t, 1, 1)), http.StatusUnauthorized},
		"寸法の指定が無い":      {"/v1/render/body", fixture.token, bytes.NewReader(encodePNG(t, 1, 1)), http.StatusBadRequest},
		"寸法が数字でない":      {"/v1/render/body?shortSide=a&maxLongSide=600", fixture.token, bytes.NewReader(encodePNG(t, 1, 1)), http.StatusBadRequest},
		"大きさを名乗る上限超過":   {renderBodyPath, fixture.token, bytes.NewReader(oversized), http.StatusRequestEntityTooLarge},
		"大きさを名乗らない上限超過": {renderBodyPath, fixture.token, io.MultiReader(bytes.NewReader(oversized)), http.StatusRequestEntityTooLarge},
		"画素数の上限超過":      {renderBodyPath, fixture.token, bytes.NewReader(encodePNG(t, 2001, 2000)), http.StatusRequestEntityTooLarge},
		"画像ではない":        {renderBodyPath, fixture.token, strings.NewReader("<svg/>"), http.StatusUnsupportedMediaType},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if status, _, body := fixture.post(t, c.path, c.token, c.body); status != c.want {
				t.Fatalf("status=%d want=%d body=%s", status, c.want, body)
			}
		})
	}
}

func TestRenderS3(t *testing.T) {
	fixture := newRenderFixture(t, map[string][]byte{"images/img/a.png": encodePNG(t, 800, 1200)})
	request := func(key string) io.Reader {
		return strings.NewReader(fmt.Sprintf(`{"source":{"bucket":"images","key":%q},"resize":{"shortSide":600,"maxLongSide":600},"output":{"format":"webp","quality":60}}`, key))
	}

	t.Run("ストレージの画像を縮小して返し、書き込まない", func(t *testing.T) {
		status, header, body := fixture.post(t, "/v1/render/s3", fixture.token, request("img/a.png"))
		assertWebP(t, status, header, body, 400, 600)
		if len(fixture.storageMethods) != 1 || fixture.storageMethods[0] != http.MethodGet {
			t.Fatalf("storage methods: %v", fixture.storageMethods)
		}
	})

	cases := map[string]struct {
		token string
		key   string
		want  int
	}{
		"JWT が無い": {"", "img/a.png", http.StatusUnauthorized},
		"キーが不正":   {fixture.token, "../a.png", http.StatusBadRequest},
		"元画像が無い":  {fixture.token, "img/missing.png", http.StatusNotFound},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if status, _, body := fixture.post(t, "/v1/render/s3", c.token, request(c.key)); status != c.want {
				t.Fatalf("status=%d want=%d body=%s", status, c.want, body)
			}
		})
	}
}
