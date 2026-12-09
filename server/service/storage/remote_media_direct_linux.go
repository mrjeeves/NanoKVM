//go:build linux

package storage

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"time"

	"NanoKVM-Server/middleware"
	"github.com/gin-gonic/gin"
)

const directMediaIdle = 2 * time.Minute

// At most one live transfer and one pending offer have a listener.
var directMediaSlots = make(chan struct{}, 2)

// RemoteMediaDirect gives an already authorized mesh peer a temporary HTTPS
// endpoint on the local network. The offer pins its certificate and scopes the
// bearer token to one media session. Ordinary KVM APIs stay on their own server.
func (s *Service) RemoteMediaDirect(c *gin.Context) {
	peer := middleware.MeshPeer(c.Request)
	routeActive := middleware.MeshRouteCheck(c.Request)
	if peer == "" || routeActive == nil || !routeActive() {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var req map[string]string
	if err := c.ShouldBindJSON(&req); err != nil || req["session"] == "" ||
		len(req["session"]) > 96 || sanitizeSession(req["session"]) != req["session"] {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	addresses := directMediaIPs()
	if len(addresses) == 0 {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	select {
	case directMediaSlots <- struct{}{}:
	default:
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	token := rand.Text()
	cert, certPEM, err := directMediaCertificate(addresses)
	if err != nil {
		<-directMediaSlots
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		<-directMediaSlots
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	engine := gin.New()
	engine.Use(gin.Recovery())
	endpoints := engine.Group("/api/storage/remote-media/session", func(ctx *gin.Context) {
		if subtle.ConstantTimeCompare([]byte(ctx.GetHeader("Authorization")), []byte("Bearer "+token)) != 1 {
			ctx.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		if !routeActive() {
			ctx.AbortWithStatus(http.StatusForbidden)
			return
		}
		lastActivity.Store(time.Now().UnixNano())
		ctx.Request = middleware.WithMeshPeer(ctx.Request, peer)
		ctx.Set("directMediaSession", req["session"])
		if ctx.Request.Method != http.MethodPost || ctx.Request.URL.Path != "/api/storage/remote-media/session" {
			if ctx.Query("session") != req["session"] {
				ctx.AbortWithStatus(http.StatusForbidden)
				return
			}
		}
	})
	endpoints.POST("", s.RemoteMediaPollOpen)
	endpoints.GET("/next", s.RemoteMediaPollNext)
	endpoints.POST("/reply", s.RemoteMediaPollReply)
	endpoints.DELETE("", s.RemoteMediaPollClose)
	server := &http.Server{
		Handler:           engine,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}},
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second,
		WriteTimeout: 35 * time.Second, IdleTimeout: 35 * time.Second,
		MaxHeaderBytes: 8192,
	}
	done := make(chan struct{})
	go func() {
		defer func() { <-directMediaSlots; close(done) }()
		_ = server.ServeTLS(ln, "", "")
	}()
	go func() {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if !routeActive() || time.Since(time.Unix(0, lastActivity.Load())) > directMediaIdle {
					_ = server.Close()
					return
				}
			}
		}
	}()
	c.JSON(http.StatusOK, gin.H{
		"addresses": addresses, "port": ln.Addr().(*net.TCPAddr).Port,
		"certificate": string(certPEM), "token": token,
	})
}

func directMediaIPs() []net.IP {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ips []net.IP
	for _, nic := range interfaces {
		if nic.Flags&net.FlagUp == 0 || nic.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := nic.Addrs()
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			if err == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() {
				ips = append(ips, net.IP(prefix.Addr().AsSlice()))
			}
		}
	}
	return ips
}

func directMediaCertificate(addresses []net.IP) (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial, IPAddresses: addresses,
		NotBefore: now.Add(-10 * time.Minute), NotAfter: now.Add(48 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}
