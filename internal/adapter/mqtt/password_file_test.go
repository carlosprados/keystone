package mqtt

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// login is what a client sent in its CONNECT.
type login struct{ user, pass string }

// loginBroker speaks just enough MQTT 3.1.1 to accept a connection: it
// records each CONNECT's credentials, answers CONNACK and SUBACK, and drops
// the connection when told to, so the client reconnects.
func loginBroker(t *testing.T) (addr string, logins chan login, drop chan struct{}) {
	t.Helper()
	return loginBrokerRC(t, new(atomic.Int32))
}

// loginBrokerRC answers every CONNACK with the return code in rc, read at
// each connection: 0 accepts, 5 refuses the credential.
func loginBrokerRC(t *testing.T, rc *atomic.Int32) (addr string, logins chan login, drop chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	logins, drop = make(chan login, 8), make(chan struct{}, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveLogin(c, logins, drop, rc)
		}
	}()
	return "tcp://" + ln.Addr().String(), logins, drop
}

func serveLogin(c net.Conn, logins chan<- login, drop <-chan struct{}, rc *atomic.Int32) {
	defer c.Close()
	go func() { <-drop; c.Close() }()
	r := bufio.NewReader(c)
	for {
		head, err := r.ReadByte()
		if err != nil {
			return
		}
		n, mul := 0, 1
		for {
			b, err := r.ReadByte()
			if err != nil {
				return
			}
			n += int(b&0x7f) * mul
			if b&0x80 == 0 {
				break
			}
			mul *= 128
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		switch head >> 4 {
		case 1: // CONNECT
			logins <- parseConnect(body)
			code := byte(rc.Load())
			c.Write([]byte{0x20, 2, 0, code})
			if code != 0 {
				return
			}
		case 8: // SUBSCRIBE: one granted QoS per filter
			id, rest := body[:2], body[2:]
			var granted []byte
			for len(rest) > 2 {
				l := int(binary.BigEndian.Uint16(rest))
				granted = append(granted, rest[2+l])
				rest = rest[3+l:]
			}
			c.Write(append([]byte{0x90, byte(2 + len(granted)), id[0], id[1]}, granted...))
		case 3: // PUBLISH: PUBACK at QoS 1
			if head&0x06 == 2 {
				l := int(binary.BigEndian.Uint16(body))
				c.Write([]byte{0x40, 2, body[2+l], body[3+l]})
			}
		case 12: // PINGREQ
			c.Write([]byte{0xd0, 0})
		}
	}
}

func parseConnect(b []byte) login {
	str := func() string {
		l := int(binary.BigEndian.Uint16(b))
		s := string(b[2 : 2+l])
		b = b[2+l:]
		return s
	}
	str() // protocol name
	flags := b[1]
	b = b[4:] // level, flags, keepalive
	str()     // client id
	if flags&0x04 != 0 {
		str()
		str() // will topic and message
	}
	var l login
	if flags&0x80 != 0 {
		l.user = str()
	}
	if flags&0x40 != 0 {
		l.pass = str()
	}
	return l
}

// TestThePasswordFileIsReadAtEveryConnection: a token re-issued on disk is
// what the next connection uses, without restarting the agent.
func TestThePasswordFileIsReadAtEveryConnection(t *testing.T) {
	addr, logins, drop := loginBroker(t)
	file := filepath.Join(t.TempDir(), "device.token")
	if err := os.WriteFile(file, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Broker, cfg.Tenant, cfg.DeviceID = addr, "acme", "pi-1"
	cfg.Username, cfg.PasswordFile = "pi-1", file
	cfg.Password = "ignored"
	cfg.PublishStateInterval, cfg.PublishHealthInterval = 0, 0
	cfg.LWTEnabled = false
	cfg.MaxReconnectWait = 200 * time.Millisecond

	a := New(cfg, plainHandler{})
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	next := func() login {
		t.Helper()
		select {
		case l := <-logins:
			return l
		case <-time.After(10 * time.Second):
			t.Fatal("no connection")
			return login{}
		}
	}
	if l := next(); l != (login{"pi-1", "first"}) {
		t.Fatalf("first connection sent %+v", l)
	}
	// Seeing the CONNECT is not being connected. Dropped before paho reads
	// the CONNACK, the attempt fails and paho retries it at once with MQTT
	// 3.1, resending the CONNECT it already built: the old password.
	waitConnected(t, a, "before the token is re-issued")
	if err := os.WriteFile(file, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	drop <- struct{}{}
	if l := next(); l != (login{"pi-1", "second"}) {
		t.Fatalf("reconnection sent %+v, want the password now in the file", l)
	}
}

// waitConnected waits until the client holds an open connection: past the
// CONNACK, not merely attempting one.
func waitConnected(t *testing.T, a *Adapter, what string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		// Not Connected(): paho's IsConnected is also true while a connection
		// is still being attempted, which would let this pass on nothing.
		a.mu.RLock()
		open := a.client != nil && a.client.IsConnectionOpen()
		a.mu.RUnlock()
		if open {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("not connected %s", what)
}
