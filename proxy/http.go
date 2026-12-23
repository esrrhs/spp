package proxy

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/gohome/network"
	"github.com/esrrhs/gohome/thread"
)

type bufferedConn struct {
	network.Conn
	br  *bufio.Reader
	buf []byte
}

func newPrefixedConn(c network.Conn, prefix []byte, br *bufio.Reader) network.Conn {
	return &bufferedConn{
		Conn: c,
		buf:  prefix,
		br:   br,
	}
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	if len(b.buf) > 0 {
		n := copy(p, b.buf)
		b.buf = b.buf[n:]
		return n, nil
	}
	if b.br != nil {
		if b.br.Buffered() > 0 {
			return b.br.Read(p)
		}
		return b.Conn.Read(p)
	}
	return b.Conn.Read(p)
}

func checkProxyAuth(authHeader, username, password string) bool {
	if username == "" && password == "" {
		return true
	}
	if authHeader == "" {
		return false
	}
	const prefix = "Basic "
	if len(authHeader) < len(prefix) || !strings.EqualFold(authHeader[:len(prefix)], prefix) {
		return false
	}
	raw := strings.TrimSpace(authHeader[len(prefix):])
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return false
	}
	expected := username + ":" + password
	return string(decoded) == expected
}

// validPort reports whether p is a plain numeric port in [0,65535].
// The port comes straight out of the request line / Host header, so a
// non-numeric one ("host:abc", "host:99999") must be rejected here instead
// of reaching net.Dial and failing with an opaque error — or, worse, being
// glued into an address that no longer parses at all (parseHost(":", ":")
// used to return "::"; found by FuzzParseHost).
func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	v := 0
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
		v = v*10 + int(p[i]-'0')
	}
	return v <= 65535
}

func parseHost(rawHost, defaultPort string) string {
	rawHost = strings.TrimSpace(rawHost)
	// Every branch below falls back to defaultPort, so a malformed one can
	// never produce a dialable address. Callers pass "80"/"443".
	if !validPort(defaultPort) {
		return ""
	}
	if host, port, err := net.SplitHostPort(rawHost); err == nil {
		// A host that still carries a colon is either an IPv6 literal or
		// garbage out of the request line ("[:]:" splits to host ":").
		// JoinHostPort would bracket either, so only the literal passes.
		if strings.Contains(host, ":") && net.ParseIP(host) == nil {
			return ""
		}
		// "host:" splits with an empty port; fall back instead of dialing a
		// portless address.
		if port == "" {
			port = defaultPort
		}
		if !validPort(port) {
			return ""
		}
		return net.JoinHostPort(host, port)
	}
	// A bracketed IPv6 literal without a port ("[::1]") is rejected by
	// SplitHostPort; strip the brackets first or JoinHostPort would double
	// them into "[[::1]]:443". Brackets around anything that is not an IP
	// ("[:]") are garbage too.
	if len(rawHost) >= 2 && rawHost[0] == '[' && rawHost[len(rawHost)-1] == ']' {
		inner := rawHost[1 : len(rawHost)-1]
		if net.ParseIP(inner) == nil {
			return ""
		}
		return net.JoinHostPort(inner, defaultPort)
	}
	// Whatever is left is either a bare IPv6 literal — JoinHostPort brackets
	// those correctly — or garbage out of the request line / Host header.
	// Garbage must not reach JoinHostPort: it brackets anything containing a
	// colon (":]" became "[:]]:0") and passes brackets straight through
	// ("[[" became "[[:0"), producing addresses that are neither dialable
	// nor readable in the logs. Report them as unparseable and let the
	// caller close the conn.
	if strings.ContainsAny(rawHost, "[]") {
		return ""
	}
	if strings.Contains(rawHost, ":") && net.ParseIP(rawHost) == nil {
		return ""
	}
	return net.JoinHostPort(rawHost, defaultPort)
}

func NewHttpInputer(wg *thread.Group, proto string, addr string, clienttype CLIENT_TYPE, config *Config, father *ProxyConn, serviceIndex int) (*Inputer, error) {
	conn, err := network.NewConn(proto)
	if conn == nil {
		return nil, err
	}

	listenconn, err := conn.Listen(addr)
	if err != nil {
		return nil, err
	}

	input := &Inputer{
		clienttype:   clienttype,
		config:       config,
		proto:        proto,
		addr:         addr,
		father:       father,
		fwg:          wg,
		serviceIndex: int32(serviceIndex),
		listenconn:   listenconn,
	}

	goSafe(wg, "Inputer listenHttp "+addr, func() {
		input.listenHttp()
	})

	loggo.Info("NewHttpInputer ok %s service=%d", addr, serviceIndex)

	return input, nil
}

func (i *Inputer) listenHttp() {
	loggo.Info("Inputer start listenHttp %s", i.addr)
	for !isExit(i.fwg) && !i.closed.Load() {
		conn, err := i.listenconn.Accept()
		if err != nil {
			if isExit(i.fwg) || i.closed.Load() {
				break
			}
			// Transient Accept failures (EMFILE etc.) must not tear down the
			// whole client group; back off and keep accepting.
			loggo.Debug("Inputer listenHttp accept fail %s %s", i.addr, err.Error())
			time.Sleep(10 * time.Millisecond)
			continue
		}

		proxyconn := &ProxyConn{conn: conn}
		if !i.spawnSonny("Inputer processHttpConn "+conn.Info(), func() {
			atomic.AddInt32(&gStateThreadNum.InputerSonnyThread, 1)
			defer atomic.AddInt32(&gStateThreadNum.InputerSonnyThread, -1)
			i.processHttpConn(proxyconn)
		}) {
			proxyconn.closeConn()
			continue
		}
	}
	loggo.Info("Inputer end listenHttp %s", i.addr)
}

func (i *Inputer) processHttpConn(proxyConn *ProxyConn) {
	loggo.Debug("processHttpConn start %s", proxyConn.conn.Info())

	if proxyConn.conn.Name() != "tcp" {
		loggo.Error("processHttpConn not tcp %s %s", proxyConn.conn.Info(), proxyConn.conn.Name())
		proxyConn.closeConn()
		// Per-connection failure: close only this conn. Returning an error to
		// the root group would tear down the entire proxy.
		return
	}

	// Bound request-line/header reading: the conn is not in i.sonny yet, so a
	// client that connects and stalls mid-request would otherwise hold a
	// goroutine and fd forever.
	cancelHandshake := handshakeWatchdog(proxyConn, localHandshakeTimeout(i.config))
	defer cancelHandshake()

	br := bufio.NewReader(proxyConn.conn)

	reqLine, err := br.ReadString('\n')
	if err != nil {
		// Client disconnected before sending a request (health probe, scanner, etc.).
		// Must not fail the Inputer group — that would tear down the whole proxy listen.
		loggo.Debug("processHttpConn ReadString reqLine fail %s %v", proxyConn.conn.Info(), err)
		proxyConn.closeConn()
		return
	}

	reqLineTrimmed := strings.TrimRight(reqLine, "\r\n")
	parts := strings.Split(reqLineTrimmed, " ")
	if len(parts) < 3 {
		loggo.Error("processHttpConn invalid reqLine %s: %s", proxyConn.conn.Info(), reqLineTrimmed)
		proxyConn.closeConn()
		return
	}

	method := strings.ToUpper(parts[0])
	rawURI := parts[1]
	protoVer := parts[2]

	var rawHeaders []string
	var hostHeader string
	var proxyAuthHeader string

	for {
		headerLine, err := br.ReadString('\n')
		if err != nil {
			// Client disconnected (or sent truncated headers): routine on the
			// open internet. Log at debug and close only this conn.
			loggo.Debug("processHttpConn ReadString header fail %s %v", proxyConn.conn.Info(), err)
			proxyConn.closeConn()
			return
		}
		trimmed := strings.TrimRight(headerLine, "\r\n")
		if trimmed == "" {
			break
		}

		colonIdx := strings.IndexByte(trimmed, ':')
		if colonIdx > 0 {
			k := strings.TrimSpace(trimmed[:colonIdx])
			v := strings.TrimSpace(trimmed[colonIdx+1:])
			if strings.EqualFold(k, "Host") {
				hostHeader = v
			} else if strings.EqualFold(k, "Proxy-Authorization") {
				proxyAuthHeader = v
				continue
			} else if strings.EqualFold(k, "Proxy-Connection") {
				rawHeaders = append(rawHeaders, "Connection: "+v+"\r\n")
				continue
			}
		}
		rawHeaders = append(rawHeaders, trimmed+"\r\n")
	}

	if !checkProxyAuth(proxyAuthHeader, i.config.Username, i.config.Password) {
		loggo.Warn("processHttpConn proxy auth fail %s", proxyConn.conn.Info())
		const http407 = "HTTP/1.1 407 Proxy Authentication Required\r\n" +
			"Proxy-Authenticate: Basic realm=\"SPP Proxy\"\r\n" +
			"Content-Length: 0\r\n\r\n"
		_, _ = proxyConn.conn.Write([]byte(http407))
		proxyConn.closeConn()
		return
	}

	// Request complete and authorized: release the handshake budget before the
	// reply/tunnel phase (liveness is handled by checkSonnyActive afterwards).
	cancelHandshake()

	if method == "CONNECT" {
		targetAddr := parseHost(rawURI, "443")
		if targetAddr == "" {
			loggo.Info("processHttpConn CONNECT bad target %s: %s", proxyConn.conn.Info(), reqLineTrimmed)
			const http400 = "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
			_, _ = proxyConn.conn.Write([]byte(http400))
			proxyConn.closeConn()
			return
		}
		const resp200 = "HTTP/1.1 200 Connection Established\r\n\r\n"
		if _, err := proxyConn.conn.Write([]byte(resp200)); err != nil {
			loggo.Error("processHttpConn write 200 fail %s %v", proxyConn.conn.Info(), err)
			proxyConn.closeConn()
			return
		}

		if br.Buffered() > 0 {
			proxyConn.conn = newPrefixedConn(proxyConn.conn, nil, br)
		}

		loggo.Debug("processHttpConn CONNECT ok %s -> %s", proxyConn.conn.Info(), targetAddr)
		if !i.spawnSonny("Inputer processProxyConn "+proxyConn.conn.Info(), func() {
			i.processProxyConn(proxyConn, targetAddr)
		}) {
			proxyConn.closeConn()
		}
		return
	}

	targetAddr := ""
	newURI := rawURI

	if strings.HasPrefix(strings.ToLower(rawURI), "http://") || strings.HasPrefix(strings.ToLower(rawURI), "https://") {
		u, err := url.Parse(rawURI)
		if err == nil && u.Host != "" {
			defaultPort := "80"
			if strings.EqualFold(u.Scheme, "https") {
				defaultPort = "443"
			}
			targetAddr = parseHost(u.Host, defaultPort)
			newURI = u.RequestURI()
			if newURI == "" {
				newURI = "/"
			}
		}
	}

	if targetAddr == "" {
		if hostHeader != "" {
			targetAddr = parseHost(hostHeader, "80")
			if targetAddr == "" {
				loggo.Info("processHttpConn bad host %s: %s", proxyConn.conn.Info(), hostHeader)
				proxyConn.closeConn()
				return
			}
		} else {
			loggo.Info("processHttpConn missing host %s: %s", proxyConn.conn.Info(), reqLineTrimmed)
			proxyConn.closeConn()
			return
		}
	}

	if hostHeader == "" && targetAddr != "" {
		rawHeaders = append(rawHeaders, "Host: "+targetAddr+"\r\n")
	}

	var prefixBuf bytes.Buffer
	prefixBuf.WriteString(method + " " + newURI + " " + protoVer + "\r\n")
	for _, h := range rawHeaders {
		prefixBuf.WriteString(h)
	}
	prefixBuf.WriteString("\r\n")

	proxyConn.conn = newPrefixedConn(proxyConn.conn, prefixBuf.Bytes(), br)

	loggo.Debug("processHttpConn HTTP ok %s -> %s", proxyConn.conn.Info(), targetAddr)
	if !i.spawnSonny("Inputer processProxyConn "+proxyConn.conn.Info(), func() {
		i.processProxyConn(proxyConn, targetAddr)
	}) {
		proxyConn.closeConn()
	}
}
