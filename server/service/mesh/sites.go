package mesh

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"NanoKVM-Server/middleware"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// siteHost is the host side of the AllMyStuff "sites" plane. It accepts a single
// advertised web port, demultiplexes inbound SiteFrames by (route, conn), and
// serves each tunneled browser connection — mapped to a meshConn — as in-process
// HTTP through the gin engine with the login bypassed (mesh roster membership is
// the auth).
type siteHost struct {
	engine      *gin.Engine
	allowedPort uint16

	// send emits one outbound SiteFrame on CHANNEL_MEDIA to a specific peer on
	// the same network that carried the route offer.
	send func(network, peer string, frame SiteFrame) error

	// nack reports a frame that arrived on a dead/foreign route back to its
	// sender as a RouteControl Reject. AllMyStuff deliberately never NACKs the
	// site plane itself, so after a bridge restart (which empties activeRoutes)
	// only we can tell a viewer its tunnel is gone — without this it keeps
	// sending frames into the void until the user gives up. Nil-able (tests).
	nack func(peer, route, reason string)

	// serveConn drives one tunneled connection. Defaults to serveHTTP (the gin
	// engine over the meshConn); overridable in tests that exercise only the
	// demux without driving HTTP.
	serveConn func(*meshConn)
	authorize func(string, *http.Request) bool

	mu sync.Mutex
	// conns is keyed by route then conn id.
	conns map[string]map[uint64]*meshConn
	// activeRoutes is the set of route ids we accepted an Offer for; only frames
	// on an active route are served. Note: an AllMyStuff viewer expires an
	// unanswered Offer after 15 s WITHOUT sending Teardown (Session::
	// expire_offer is deliberately message-less) and re-offers under a fresh
	// route id, so entries here can go stale; they're small, and a reject on
	// the next stray frame (see nack) settles the peer's side.
	activeRoutes map[string]siteRoute // route id -> offer network + peer
	// seenFrames makes channel delivery idempotent. A daemon can briefly retain
	// more than one event subscription across reconnects, delivering the exact
	// same Open/Data/Close frame more than once. Without deduplication a repeated
	// Open replaces the live conn and repeated Data corrupts its byte stream.
	seenFrames map[string]*siteFrameWindow
	// lastNack rate-limits per-route Reject replies: a viewer draining a full
	// pipe onto a dead route must produce one reject, not one per frame.
	lastNack map[string]time.Time
}

type siteRoute struct {
	network string
	peer    string
}

type siteFrameKey struct {
	seq  uint64
	conn uint64
	kind SiteEventKind
}

type siteFrameWindow struct {
	seen  map[siteFrameKey]struct{}
	order []siteFrameKey
}

const siteFrameDedupWindow = 512

func newSiteHost(engine *gin.Engine, allowedPort uint16, send func(network, peer string, frame SiteFrame) error) *siteHost {
	h := &siteHost{
		engine:       engine,
		allowedPort:  allowedPort,
		send:         send,
		conns:        make(map[string]map[uint64]*meshConn),
		activeRoutes: make(map[string]siteRoute),
		seenFrames:   make(map[string]*siteFrameWindow),
		lastNack:     make(map[string]time.Time),
	}
	h.serveConn = h.serveHTTP
	return h
}

// markRouteActive records that we accepted a site route Offer from peer, so its
// media SiteFrames are served.
func (h *siteHost) markRouteActive(route, network, peer string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if active, ok := h.activeRoutes[route]; ok && active.peer != peer {
		return false
	}
	h.activeRoutes[route] = siteRoute{network: network, peer: peer}
	return true
}

// tearDownRoute closes every connection of a route and drops it from the active
// set (honoring a RouteControl Teardown).
func (h *siteHost) tearDownRoute(route string) {
	h.mu.Lock()
	conns := h.conns[route]
	delete(h.conns, route)
	delete(h.activeRoutes, route)
	delete(h.seenFrames, route)
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// tearDownPeer closes every tunneled connection offered by one peer (matched on
// its pubkey part) and forgets those routes — the path taken when a technician's
// CEC authorisation expires while their tunnel is still open, where no Teardown
// will arrive because the viewer hasn't finished.
func (h *siteHost) tearDownPeer(pubkey string) {
	h.mu.Lock()
	var closing []*meshConn
	for route, target := range h.activeRoutes {
		if pubkeyPart(target.peer) != pubkey {
			continue
		}
		for _, c := range h.conns[route] {
			closing = append(closing, c)
		}
		delete(h.conns, route)
		delete(h.activeRoutes, route)
		delete(h.seenFrames, route)
	}
	h.mu.Unlock()
	for _, c := range closing {
		_ = c.Close()
	}
}

// tearDownAll closes every tunneled connection and forgets every route — the
// daemon-connection-dropped path, where no Teardown/Close frame can ever
// arrive to do it per-route.
func (h *siteHost) tearDownAll() {
	h.mu.Lock()
	conns := h.conns
	h.conns = make(map[string]map[uint64]*meshConn)
	h.activeRoutes = make(map[string]siteRoute)
	h.seenFrames = make(map[string]*siteFrameWindow)
	h.mu.Unlock()
	for _, byConn := range conns {
		for _, c := range byConn {
			_ = c.Close()
		}
	}
}

// routePeer returns the peer a route was offered by, if active.
func (h *siteHost) routePeer(route string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	target, ok := h.activeRoutes[route]
	return target.peer, ok
}

// routeTarget returns the immutable destination selected when the site route
// was accepted. A route's response traffic must use this exact network: the
// same peer may share several meshes, and a successful local enqueue on a
// different (stale) mesh is not end-to-end delivery.
func (h *siteHost) routeTarget(route string) (siteRoute, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	target, ok := h.activeRoutes[route]
	return target, ok
}

// duplicateFrame reports whether this exact frame was already delivered on
// the route. The bounded arrival-order window tolerates interleaving across
// connections without assuming sequence numbers arrive strictly in order.
func (h *siteHost) duplicateFrame(route string, f SiteFrame) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	window := h.seenFrames[route]
	if window == nil {
		window = &siteFrameWindow{seen: make(map[siteFrameKey]struct{})}
		h.seenFrames[route] = window
	}
	key := siteFrameKey{seq: f.Seq, conn: f.Conn, kind: f.Kind}
	if _, exists := window.seen[key]; exists {
		return true
	}
	window.seen[key] = struct{}{}
	window.order = append(window.order, key)
	if len(window.order) > siteFrameDedupWindow {
		oldest := window.order[0]
		window.order = window.order[1:]
		delete(window.seen, oldest)
	}
	return false
}

// nackCooldown bounds how often one dead route is NACKed; a viewer draining a
// full pipe onto it must produce one reject, not one per frame.
const nackCooldown = 30 * time.Second

// nackDeadRoute replies to a frame on a dead/foreign route with a rate-limited
// RouteControl Reject so the sender tears its side down instead of tunneling
// into the void.
func (h *siteHost) nackDeadRoute(peer, route string) {
	if h.nack == nil {
		return
	}
	h.mu.Lock()
	if t, ok := h.lastNack[route]; ok && time.Since(t) < nackCooldown {
		h.mu.Unlock()
		return
	}
	// Keep the rate-limit map from growing without bound across many
	// short-lived route ids: long-expired entries have done their job.
	if len(h.lastNack) > 64 {
		for r, t := range h.lastNack {
			if time.Since(t) > 10*nackCooldown {
				delete(h.lastNack, r)
			}
		}
	}
	h.lastNack[route] = time.Now()
	h.mu.Unlock()
	h.nack(peer, route, "route not live on this KVM — re-offer to reconnect")
}

// handleFrame processes one inbound SiteFrame for a route. peer is the sender.
func (h *siteHost) handleFrame(peer string, f SiteFrame) {
	// Only serve frames on a route whose Offer we accepted, and only from the
	// peer that made that offer (the mesh authenticates the sender).
	target, active := h.routeTarget(f.Route)
	if !active || target.peer != peer {
		log.Debugf("mesh: dropping site frame on inactive/foreign route %s", f.Route)
		h.nackDeadRoute(peer, f.Route)
		return
	}
	if h.duplicateFrame(f.Route, f) {
		return
	}

	switch f.Kind {
	case SiteEventKindOpen:
		h.handleOpen(peer, f)
	case SiteEventKindData:
		if c := h.lookup(f.Route, f.Conn); c != nil {
			c.feed(f.Data)
		}
	case SiteEventKindClose:
		if c := h.lookup(f.Route, f.Conn); c != nil {
			c.remoteClose()
		}
	default:
		// Unknown event kind — ignore (forward-compat).
	}
}

// handleOpen validates the requested port against our allow-list and, if it
// matches, spins up a meshConn served by the gin engine.
func (h *siteHost) handleOpen(peer string, f SiteFrame) {
	target, active := h.routeTarget(f.Route)
	if !active || target.peer != peer {
		h.nackDeadRoute(peer, f.Route)
		return
	}
	if f.Port != h.allowedPort {
		// The advert is the allow-list: refuse anything else by immediately
		// closing the connection.
		log.Warnf("mesh: site open for unadvertised port %d (allow %d); refusing", f.Port, h.allowedPort)
		_ = h.send(target.network, peer, NewSiteClose(f.Route, 0, f.Conn))
		return
	}

	send := func(frame SiteFrame) error { return h.send(target.network, peer, frame) }
	c := newMeshConn(f.Route, f.Conn, send)

	h.mu.Lock()
	if h.conns[f.Route] == nil {
		h.conns[f.Route] = make(map[uint64]*meshConn)
	}
	// If a conn id is reused, close the stale one first.
	if old := h.conns[f.Route][f.Conn]; old != nil {
		_ = old.Close()
	}
	h.conns[f.Route][f.Conn] = c
	h.mu.Unlock()

	go h.serveConn(c)
}

// lookup returns the meshConn for (route, conn), or nil.
func (h *siteHost) lookup(route string, conn uint64) *meshConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	if byRoute := h.conns[route]; byRoute != nil {
		return byRoute[conn]
	}
	return nil
}

// drop removes a finished conn from the table.
func (h *siteHost) drop(route string, conn uint64) {
	h.mu.Lock()
	if byRoute := h.conns[route]; byRoute != nil {
		delete(byRoute, conn)
		if len(byRoute) == 0 {
			delete(h.conns, route)
		}
	}
	h.mu.Unlock()
}

// serveHTTP runs http.Serve over a one-shot listener that yields c exactly once,
// using a handler that wraps the gin engine and marks each request mesh-
// authenticated. This serves one browser TCP connection (mapped to one mesh
// conn) as in-process HTTP with auth bypassed; a WebSocket upgrade works because
// http's hijack returns our meshConn.
func (h *siteHost) serveHTTP(c *meshConn) {
	defer h.drop(c.route, c.conn)
	defer c.Close()

	peer, _ := h.routePeer(c.route)
	handler := meshAuthHandler{engine: h.engine, authorize: h.authorize, peer: peer, routeActive: func() bool {
		target, active := h.routeTarget(c.route)
		return active && target.peer == peer
	}}
	srv := &http.Server{Handler: handler}
	// http.Serve consumes the listener; oneShotListener returns c once then
	// blocks until c closes, at which point Accept returns an error and Serve
	// exits cleanly.
	ln := newOneShotListener(c)
	_ = srv.Serve(ln)
}

// meshAuthHandler wraps the gin engine, marking every request mesh-authenticated
// so the token middleware passes without a login cookie.
type meshPeerKey struct{}

type meshAuthHandler struct {
	authorize   func(string, *http.Request) bool
	routeActive func() bool
	peer        string
	engine      *gin.Engine
}

func (m meshAuthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if m.authorize != nil && (m.routeActive == nil || !m.routeActive() || !m.authorize(m.peer, r)) {
		http.Error(w, "This operation requires device administration.", http.StatusForbidden)
		return
	}
	r = middleware.WithMeshAuth(r)
	r = middleware.WithMeshPeer(r, m.peer)
	if m.routeActive != nil {
		r = middleware.WithMeshRouteCheck(r, m.routeActive)
	}
	r = r.WithContext(context.WithValue(r.Context(), meshPeerKey{}, m.peer))
	if !acceptsGzip(r) {
		m.engine.ServeHTTP(w, r)
		return
	}
	// See compress.go: on this transport compression buys round-trips, not just
	// bytes, and round-trips are what the tunnel runs out of.
	gw := &gzipWriter{ResponseWriter: w}
	defer gw.close()
	m.engine.ServeHTTP(gw, r)
}

// oneShotListener is a net.Listener that yields a single pre-built conn once,
// then blocks Accept until that conn closes (and reports an error so http.Serve
// stops). This lets us drive http.Serve per tunneled connection.
type oneShotListener struct {
	conn     *meshConn
	once     sync.Once
	yielded  chan net.Conn
	closedCh chan struct{}
}

func newOneShotListener(c *meshConn) *oneShotListener {
	l := &oneShotListener{
		conn:     c,
		yielded:  make(chan net.Conn, 1),
		closedCh: make(chan struct{}),
	}
	l.yielded <- c
	return l
}

// Accept yields the conn once, then blocks until the conn (or listener) closes.
func (l *oneShotListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.yielded:
		return c, nil
	case <-l.closedCh:
		return nil, net.ErrClosed
	case <-l.conn.closed:
		return nil, net.ErrClosed
	}
}

// Close stops the listener. The served conn is closed by serve()'s defer.
func (l *oneShotListener) Close() error {
	l.once.Do(func() { close(l.closedCh) })
	return nil
}

// Addr implements net.Listener.
func (l *oneShotListener) Addr() net.Addr { return meshAddr(l.conn.route) }
