//go:build linux

package storage

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"NanoKVM-Server/middleware"
	"github.com/gin-gonic/gin"
)

func TestDirectMediaRequiresLiveMeshRouteAndSessionToken(t *testing.T) {
	engine := gin.New()
	service := &Service{remote: newRemoteMediaManager()}
	var active atomic.Bool
	engine.POST("/offer", func(c *gin.Context) {
		if c.GetHeader("X-Test-Mesh") != "" {
			c.Request = middleware.WithMeshPeer(c.Request, "test-peer")
			c.Request = middleware.WithMeshRouteCheck(c.Request, active.Load)
		}
		service.RemoteMediaDirect(c)
	})

	offer := func(mesh bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("{\"session\":\"media-id\"}"))
		req.Header.Set("Content-Type", "application/json")
		if mesh {
			req.Header.Set("X-Test-Mesh", "true")
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	if got := offer(false).Code; got != http.StatusForbidden {
		t.Fatalf("untrusted offer got %d", got)
	}
	if got := offer(true).Code; got != http.StatusForbidden {
		t.Fatalf("inactive Site got %d", got)
	}
	if len(directMediaIPs()) == 0 {
		t.Skip("TLS integration requires a private IPv4 interface")
	}
	active.Store(true)
	defer active.Store(false)
	rec := offer(true)
	if rec.Code != http.StatusOK {
		t.Fatalf("trusted offer got %d: %s", rec.Code, rec.Body)
	}
	var ticket struct {
		Addresses   []string
		Port        int
		Certificate string
		Token       string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ticket); err != nil {
		t.Fatal(err)
	}
	trust := x509.NewCertPool()
	if !trust.AppendCertsFromPEM([]byte(ticket.Certificate)) {
		t.Fatal("offer certificate did not parse")
	}
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: trust, MinVersion: tls.VersionTLS13}},
		Timeout:   3 * time.Second,
	}
	defer client.CloseIdleConnections()
	host := net.JoinHostPort(ticket.Addresses[0], strconv.Itoa(ticket.Port))
	probe := func(session, token string, want int) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "https://"+host+"/api/storage/remote-media/session/next?session="+session, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("expected HTTP %d, got %d", want, res.StatusCode)
		}
	}
	probe("media-id", "wrong", http.StatusUnauthorized)
	probe("wrong", ticket.Token, http.StatusForbidden)
	probe("media-id", ticket.Token, http.StatusGone)
	active.Store(false)
	probe("media-id", ticket.Token, http.StatusForbidden)
}
