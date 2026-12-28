package dns

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	dnstt "github.com/QcomWrt/Q-SSH-WORKER/transport/dns/internal/dns"
	turbotunnel "github.com/QcomWrt/Q-SSH-WORKER/transport/dns/internal/turbotunnel"

	"github.com/QcomWrt/Q-SSH-WORKER/debug"
)

const (
	numPadding        = 3
	numPaddingForPoll = 8

	initPollDelay       = 50 * time.Millisecond
	maxHandshakePoll    = 350 * time.Millisecond
	maxPollDelay        = 1500 * time.Millisecond
	pollDelayMultiplier = 1.5

	pollLimit        = 64
	initialPollBurst = 2

	rrTypeNULL  uint16 = 10
	rrTypeSVCB  uint16 = 64 // VX
	rrTypeHTTPS uint16 = 65 // RX

	minSendIntervalActive = 120 * time.Millisecond
	minSendIntervalIdle   = 80 * time.Millisecond

	activeTimeout   = 1500 * time.Millisecond
	handshakeWindow = 4 * time.Second
)

var lowerBase32Encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

type DNSPacketConn struct {
	clientID   turbotunnel.ClientID
	remoteAddr net.Addr
	domain     dnstt.Name
	qtype      uint16
	pollChan   chan struct{}
	sendQueue  chan []byte
	done       chan struct{}
	closeOnce  sync.Once
	*turbotunnel.QueuePacketConn
	createdAt    time.Time
	lastSend     time.Time
	lastDataRecv atomic.Int64 // UnixNano
}

func NewDNSPacketConn(transport net.PacketConn, addr net.Addr, domain dnstt.Name, queryType string) *DNSPacketConn {
	var qt uint16 = uint16(dnstt.RRTypeTXT)
	switch {
	case strings.EqualFold(queryType, "NULL"):
		qt = rrTypeNULL
	case strings.EqualFold(queryType, "VX"), strings.EqualFold(queryType, "SVCB"):
		qt = rrTypeSVCB
	case strings.EqualFold(queryType, "RX"), strings.EqualFold(queryType, "HTTPS"):
		qt = rrTypeHTTPS
	}

	clientID := turbotunnel.NewClientID()
	now := time.Now()
	c := &DNSPacketConn{
		clientID:        clientID,
		remoteAddr:      addr,
		domain:          domain,
		qtype:           qt,
		pollChan:        make(chan struct{}, pollLimit),
		sendQueue:       make(chan []byte, turbotunnel.QueueSize),
		done:            make(chan struct{}),
		QueuePacketConn: turbotunnel.NewQueuePacketConn(clientID, 0),
		createdAt:       now,
	}
	c.lastDataRecv.Store(now.UnixNano())

	for i := 0; i < initialPollBurst; i++ {
		select {
		case c.pollChan <- struct{}{}:
		default:
		}
	}

	go func() {
		if err := c.recvLoop(transport); err != nil {
			select {
			case <-c.done:
				return
			default:
				debug.Printf("[SLOWDNS DEBUG] recvLoop berhenti: %v", err)
			}
		}
	}()
	go func() {
		if err := c.sendLoop(transport, addr); err != nil {
			select {
			case <-c.done:
				return
			default:
				debug.Printf("[SLOWDNS DEBUG] sendLoop berhenti: %v", err)
			}
		}
	}()
	return c
}

func (c *DNSPacketConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
	})
	return c.QueuePacketConn.Close()
}

// WriteTo menimpa QueuePacketConn.WriteTo agar paket dari kcp.NewConn3 tidak hilang
// akibat perbedaan pointer net.Addr pada map RemoteMap.
func (c *DNSPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	debug.Printf("[CEK DATA] Ada data masuk untuk dikirim: %d bytes", len(p))
	buf := make([]byte, len(p))
	copy(buf, p)
	select {
	case <-c.done:
		return 0, net.ErrClosed
	case c.sendQueue <- buf:
		return len(buf), nil
	default:
		debug.Printf("[SLOWDNS DEBUG] sendQueue penuh, paket %d bytes di-drop", len(p))
		return len(buf), nil
	}
}

func decodeRDataSVCB(rdata []byte) ([]byte, error) {
	if len(rdata) < 3 {
		return nil, fmt.Errorf("rdata SVCB/HTTPS terlalu pendek: %d", len(rdata))
	}

	offset := 2
	for offset < len(rdata) {
		labelLen := int(rdata[offset])
		offset++
		if labelLen == 0 {
			break
		}
		if labelLen&0xC0 != 0 {
			return nil, fmt.Errorf("kompresi pointer tidak valid pada TargetName SVCB")
		}
		offset += labelLen
		if offset > len(rdata) {
			return nil, fmt.Errorf("TargetName SVCB terpotong")
		}
	}

	for offset+4 <= len(rdata) {
		key := binary.BigEndian.Uint16(rdata[offset : offset+2])
		valLen := int(binary.BigEndian.Uint16(rdata[offset+2 : offset+4]))
		offset += 4

		if offset+valLen > len(rdata) {
			return nil, fmt.Errorf("panjang SvcParam melebihi batas rdata")
		}

		if key == 0xff00 {
			return rdata[offset : offset+valLen], nil
		}

		offset += valLen
	}

	return nil, fmt.Errorf("SvcParamKey 0xff00 tidak ditemukan")
}

func dnsResponsePayload(resp *dnstt.Message, domain dnstt.Name) []byte {
	if resp.Flags&0x8000 != 0x8000 {
		return nil
	}
	if resp.Flags&0x000f != dnstt.RcodeNoError {
		return nil
	}
	if len(resp.Answer) != 1 {
		return nil
	}
	answer := resp.Answer[0]

	if _, ok := answer.Name.TrimSuffix(domain); !ok {
		return nil
	}

	switch uint16(answer.Type) {
	case uint16(dnstt.RRTypeTXT):
		payload, err := dnstt.DecodeRDataTXT(answer.Data)
		if err != nil {
			return nil
		}
		return payload
	case rrTypeNULL:
		return answer.Data
	case rrTypeSVCB, rrTypeHTTPS:
		payload, err := decodeRDataSVCB(answer.Data)
		if err != nil {
			debug.Printf("[SLOWDNS DEBUG] decodeRDataSVCB err: %v", err)
			return nil
		}
		return payload
	default:
		return nil
	}
}

func nextPacket(r *bytes.Reader) ([]byte, error) {
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	if int(n) > r.Len() {
		return nil, fmt.Errorf("panjang paket %d melebihi sisa payload %d", n, r.Len())
	}
	p := make([]byte, n)
	_, err := io.ReadFull(r, p)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return p, err
}

func hasKCPPayload(p []byte) bool {
	// Header KCP minimal 24 byte: conv(4) + cmd(1) + frg(1) + wnd(2) + ts(4) + sn(4) + una(4) + len(4)
	if len(p) < 24 {
		return false
	}
	dataLen := binary.LittleEndian.Uint32(p[20:24])
	return dataLen > 0
}

func (c *DNSPacketConn) recvLoop(transport net.PacketConn) error {
	for {
		var buf [4096]byte
		n, _, err := transport.ReadFrom(buf[:])
		if err != nil {
			return err
		}

		resp, err := dnstt.MessageFromWireFormat(buf[:n])
		if err != nil {
			continue
		}

		if len(resp.Answer) > 0 && len(resp.Answer[0].Data) > 1 {
			debug.Printf("[CEK TXT] AnswerCount=%d Flags=0x%x Type=%d DataLen=%d Hex=%x",
				len(resp.Answer), resp.Flags, resp.Answer[0].Type, len(resp.Answer[0].Data), resp.Answer[0].Data)
		}

		payload := dnsResponsePayload(&resp, c.domain)
		if payload == nil {
			if rcode := resp.Flags & 0x000f; rcode != dnstt.RcodeNoError {
				debug.Printf("[CEK MASUK] Balasan DNS error rcode=%d", rcode)
			}
			continue
		}

		r := bytes.NewReader(payload)
		found := false
		hasPayload := false
		for {
			p, err := nextPacket(r)
			if err != nil {
				if err != io.EOF {
					debug.Printf("[SLOWDNS DEBUG] nextPacket err: %v", err)
				}
				break
			}
			found = true
			if hasKCPPayload(p) {
				hasPayload = true
			}
			debug.Printf("[CEK MASUK] Masuk QueueIncoming: %d bytes", len(p))
			c.QueuePacketConn.QueueIncoming(p, c.remoteAddr)
		}

		if found {
			c.lastDataRecv.Store(time.Now().UnixNano())
			if hasPayload {
				select {
				case c.pollChan <- struct{}{}:
				default:
				}
			}
		}
	}
}

func chunks(p []byte, n int) [][]byte {
	var result [][]byte
	for len(p) > 0 {
		sz := len(p)
		if sz > n {
			sz = n
		}
		result = append(result, p[:sz])
		p = p[sz:]
	}
	return result
}

func (c *DNSPacketConn) isActivePhase() bool {
	now := time.Now()
	if now.Sub(c.createdAt) < handshakeWindow {
		return true
	}
	return now.Sub(time.Unix(0, c.lastDataRecv.Load())) < activeTimeout
}

func (c *DNSPacketConn) send(transport net.PacketConn, p []byte, addr net.Addr) error {
	if len(p) >= 224 {
		return fmt.Errorf("paket terlalu panjang: %d", len(p))
	}

	interval := minSendIntervalIdle
	if len(p) > 0 || c.isActivePhase() {
		interval = minSendIntervalActive
	}

	if d := interval - time.Since(c.lastSend); d > 0 {
		time.Sleep(d)
	}
	c.lastSend = time.Now()

	var decodedBuf [256]byte
	nPad := numPadding
	if len(p) == 0 {
		nPad = numPaddingForPoll
	}

	copy(decodedBuf[:8], c.clientID[:])
	decodedBuf[8] = byte(224 + nPad)
	_, _ = rand.Read(decodedBuf[9 : 9+nPad])

	offset := 9 + nPad
	if len(p) > 0 {
		decodedBuf[offset] = byte(len(p))
		copy(decodedBuf[offset+1:], p)
		offset += 1 + len(p)
	}

	decoded := decodedBuf[:offset]

	encodedLen := lowerBase32Encoding.EncodedLen(len(decoded))
	var encodedBuf [512]byte
	lowerBase32Encoding.Encode(encodedBuf[:encodedLen], decoded)
	encoded := encodedBuf[:encodedLen]

	labels := chunks(encoded, 63)
	labels = append(labels, c.domain...)
	name, err := dnstt.NewName(labels)
	if err != nil {
		return err
	}

	var id uint16
	_ = binary.Read(rand.Reader, binary.BigEndian, &id)
	query := &dnstt.Message{
		ID:    id,
		Flags: 0x0100,
		Question: []dnstt.Question{
			{
				Name:  name,
				Type:  c.qtype,
				Class: dnstt.ClassIN,
			},
		},
		Additional: []dnstt.RR{
			{
				Name:  dnstt.Name{},
				Type:  dnstt.RRTypeOPT,
				Class: 4096,
				TTL:   0,
				Data:  []byte{},
			},
		},
	}
	buf, err := query.WireFormat()
	if err != nil {
		return err
	}

	_, err = transport.WriteTo(buf, addr)
	if err != nil {
		return err
	}
	debug.Printf("[CEK KIRIM] ID=0x%04x qtype=%d pktLen=%d wireLen=%d", id, c.qtype, len(p), len(buf))
	return nil
}

func (c *DNSPacketConn) sendLoop(transport net.PacketConn, addr net.Addr) error {
	pollDelay := initPollDelay
	pollTimer := time.NewTimer(pollDelay)
	defer pollTimer.Stop()

	for {
		var p []byte
		pollTimerExpired := false

		select {
		case <-c.done:
			return nil
		case p = <-c.sendQueue:
		default:
			select {
			case <-c.done:
				return nil
			case p = <-c.sendQueue:
			case <-c.pollChan:
			case <-pollTimer.C:
				pollTimerExpired = true
			}
		}

		if len(p) > 0 {
			select {
			case c.pollChan <- struct{}{}:
			default:
			}
		}

		currentMaxDelay := maxPollDelay
		if c.isActivePhase() {
			currentMaxDelay = maxHandshakePoll
		}

		if pollTimerExpired {
			pollDelay = time.Duration(float64(pollDelay) * pollDelayMultiplier)
			if pollDelay > currentMaxDelay {
				pollDelay = currentMaxDelay
			}
		} else {
			if !pollTimer.Stop() {
				select {
				case <-pollTimer.C:
				default:
				}
			}
			pollDelay = initPollDelay
		}
		pollTimer.Reset(pollDelay)

		if err := c.send(transport, p, addr); err != nil {
			select {
			case <-c.done:
				return nil
			default:
				debug.Printf("[SLOWDNS DEBUG] send: %v", err)
			}
		}
	}
}