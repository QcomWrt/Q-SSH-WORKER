package dns

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/xtaci/kcp-go/v5"
	"github.com/xtaci/smux"

	"github.com/QcomWrt/Q-SSH-WORKER/config"
	qdebug "github.com/QcomWrt/Q-SSH-WORKER/debug"
	"github.com/QcomWrt/Q-SSH-WORKER/logger"
	dnstt "github.com/QcomWrt/Q-SSH-WORKER/transport/dns/internal/dns"
	"github.com/QcomWrt/Q-SSH-WORKER/transport/dns/noise"
)

const (
	smuxKeepAlive    = 2 * time.Minute
	smuxMaxBuffer    = 1 * 1024 * 1024
	watchInterval    = 2 * time.Second
	singleAttemptTTL = 25 * time.Second
)

// Dial membuka sesi SlowDNS dengan retry otomatis menggunakan ClientID baru jika sesi pertama timeout.
func Dial(ctx context.Context, cfg *config.Config) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if cfg.DNS.TargetDomain == "" || cfg.DNS.PubKey == "" {
		err := fmt.Errorf("target_domain atau pubkey kosong")
		logger.SlowDNSConfigError(err.Error())
		return nil, err
	}

	pubkey, err := noise.DecodeKey(cfg.DNS.PubKey)
	if err != nil {
		logger.SlowDNSError(fmt.Errorf("pubkey tidak valid: %w", err))
		return nil, err
	}

	domain, err := dnstt.ParseName(cfg.DNS.TargetDomain)
	if err != nil {
		logger.SlowDNSError(fmt.Errorf("target_domain tidak valid: %w", err))
		return nil, err
	}

	nameserver := normalizeResolver(cfg.DNS.Nameserver)
	qdebug.SlowDNSConnectingDetails(nameserver, cfg.DNS.TargetDomain)

	mtu := mtuFor(cfg.DNS.TargetDomain)
	if mtu < 80 {
		err := fmt.Errorf("domain %s hanya menyisakan %d byte untuk payload", cfg.DNS.TargetDomain, mtu)
		logger.SlowDNSError(err)
		return nil, err
	}

	networkType := "udp4"
	remoteAddr, err := net.ResolveUDPAddr("udp4", nameserver)
	if err != nil {
		networkType = "udp"
		remoteAddr, err = net.ResolveUDPAddr("udp", nameserver)
		if err != nil {
			logger.SlowDNSResolverError(nameserver, err)
			return nil, err
		}
	}

	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		attemptCtx, cancel := context.WithTimeout(ctx, singleAttemptTTL)
		conn, err := dialOnce(attemptCtx, networkType, remoteAddr, nameserver, domain, cfg.DNS.QueryType, pubkey, mtu)
		cancel()

		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		qdebug.Printf("[SLOWDNS DEBUG] percobaan #%d gagal (%v), mencoba ulang dengan ClientID baru...", attempt, err)
	}

	logger.SlowDNSError(lastErr)
	return nil, lastErr
}

func dialOnce(
	ctx context.Context,
	networkType string,
	remoteAddr *net.UDPAddr,
	nameserver string,
	domain dnstt.Name,
	queryType string,
	pubkey []byte,
	mtu int,
) (net.Conn, error) {
	udpConn, err := net.ListenUDP(networkType, nil)
	if err != nil {
		logger.SlowDNSResolverError(nameserver, err)
		return nil, err
	}

	pconn := NewDNSPacketConn(udpConn, remoteAddr, domain, queryType)

	closeAll := func() {
		pconn.Close()
		_ = udpConn.Close()
	}

	var conv uint32
	if err := binary.Read(rand.Reader, binary.BigEndian, &conv); err != nil {
		closeAll()
		return nil, fmt.Errorf("membuat conv KCP: %w", err)
	}
	if conv == 0 {
		conv = 1
	}

	kcpConn, err := kcp.NewConn3(conv, remoteAddr, nil, 0, 0, pconn)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("membuka KCP: %w", err)
	}
	if err := configureKCP(kcpConn, mtu); err != nil {
		_ = kcpConn.Close()
		closeAll()
		return nil, err
	}

	stopAbort := context.AfterFunc(ctx, func() {
		_ = kcpConn.Close()
		closeAll()
	})

	rw, err := noise.NewClient(loggedConn{kcpConn}, pubkey)
	stillActive := stopAbort()
	if err != nil {
		qdebug.Printf("[SLOWDNS DEBUG] noise.NewClient error: %v (stillActive=%v)", err, stillActive)
	}
	if !stillActive || err != nil {
		_ = kcpConn.Close()
		closeAll()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err == nil {
			err = errors.New("dial SlowDNS dibatalkan")
		}
		return nil, fmt.Errorf("handshake DNSTT gagal: %w", err)
	}

	smuxCfg := smux.DefaultConfig()
	smuxCfg.Version = 1 // Wajib v1 agar kompatibel dengan dnstt-server / hc-slowdns
	smuxCfg.KeepAliveTimeout = smuxKeepAlive
	smuxCfg.MaxStreamBuffer = smuxMaxBuffer

	sess, err := smux.Client(rw, smuxCfg)
	if err != nil {
		_ = kcpConn.Close()
		closeAll()
		return nil, fmt.Errorf("membuka smux: %w", err)
	}

	stream, err := sess.OpenStream()
	if err != nil {
		_ = sess.Close()
		_ = kcpConn.Close()
		closeAll()
		return nil, fmt.Errorf("membuka stream smux: %w", err)
	}

	go watchClosed("smux", func() bool { return sess.IsClosed() })

	return &streamConn{
		stream:  stream,
		sess:    sess,
		kcpConn: kcpConn,
		pconn:   pconn,
		udpConn: udpConn,
		local:   udpConn.LocalAddr(),
		remote:  remoteAddr,
	}, nil
}

type loggedConn struct {
	*kcp.UDPSession
}

func (l loggedConn) Read(b []byte) (int, error) {
	n, err := l.UDPSession.Read(b)
	if n > 0 {
		qdebug.Printf("[SLOWDNS DEBUG] KCP berhasil keluarkan data ke Noise: %d bytes", n)
	}
	if err != nil && !errors.Is(err, io.ErrClosedPipe) && !strings.Contains(err.Error(), "closed pipe") {
		qdebug.Printf("[SLOWDNS DEBUG] kcp Read error: %v", err)
	}
	return n, err
}

func (l loggedConn) Write(b []byte) (int, error) {
	n, err := l.UDPSession.Write(b)
	if n > 0 {
		qdebug.Printf("[SLOWDNS DEBUG] Noise kirim ke KCP: %d bytes", n)
	}
	if err != nil && !errors.Is(err, io.ErrClosedPipe) && !strings.Contains(err.Error(), "closed pipe") {
		qdebug.Printf("[SLOWDNS DEBUG] kcp Write error: %v", err)
	}
	return n, err
}

func watchClosed(name string, closed func() bool) {
	t := time.NewTicker(watchInterval)
	defer t.Stop()
	for range t.C {
		if closed() {
			qdebug.Printf("[SLOWDNS DEBUG] layer %s tertutup", name)
			return
		}
	}
}

func configureKCP(c *kcp.UDPSession, mtu int) error {
	c.SetStreamMode(true)
	c.SetNoDelay(1, 10, 2, 1)
	c.SetWindowSize(64, 128)

	if mtu > 470 {
		mtu = 470
	}

	if ok := c.SetMtu(mtu); !ok {
		return fmt.Errorf("gagal set MTU KCP ke %d", mtu)
	}
	return nil
}

func mtuFor(domain string) int {
	return nameCapacity(domain) - 8 - 1 - numPadding - 1
}

func nameCapacity(domain string) int {
	capacity := 255 - 1
	for _, label := range strings.Split(domain, ".") {
		if label == "" {
			continue
		}
		capacity -= len(label) + 1
	}
	capacity = capacity * 63 / 64
	capacity = capacity * 5 / 8
	return capacity
}

func normalizeResolver(addr string) string {
	if addr == "" {
		return "1.1.1.1:53"
	}
	if !strings.Contains(addr, ":") {
		return addr + ":53"
	}
	return addr
}

type streamConn struct {
	stream  *smux.Stream
	sess    *smux.Session
	kcpConn *kcp.UDPSession
	pconn   net.PacketConn
	udpConn *net.UDPConn
	local   net.Addr
	remote  net.Addr
}

func (c *streamConn) Read(b []byte) (int, error)  { return c.stream.Read(b) }
func (c *streamConn) Write(b []byte) (int, error) { return c.stream.Write(b) }

func (c *streamConn) Close() error {
	_ = c.stream.Close()
	_ = c.sess.Close()
	_ = c.kcpConn.Close()
	err := c.pconn.Close()
	if c.udpConn != nil {
		_ = c.udpConn.Close()
	}
	return err
}

func (c *streamConn) LocalAddr() net.Addr  { return c.local }
func (c *streamConn) RemoteAddr() net.Addr { return c.remote }

func (c *streamConn) SetDeadline(t time.Time) error {
	if err := c.stream.SetReadDeadline(t); err != nil {
		return err
	}
	return c.stream.SetWriteDeadline(t)
}

func (c *streamConn) SetReadDeadline(t time.Time) error  { return c.stream.SetReadDeadline(t) }
func (c *streamConn) SetWriteDeadline(t time.Time) error { return c.stream.SetWriteDeadline(t) }