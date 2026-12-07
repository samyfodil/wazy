package wasip2

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

// pipeConn is a TCP connection and the peer end, which sees it close.
func pipeConn(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	peer, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); peer.Close() })
	return c, peer
}

func closedByHost(t *testing.T, peer net.Conn) bool {
	t.Helper()
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err := peer.Read(make([]byte, 1))
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

// Dropping a socket closes it, and an instance closing closes the sockets
// its guest never dropped; a rep this package did not mint is no socket.
func TestSocketsCloseOnDropAndClose(t *testing.T) {
	s := newWasiSockets(nil, nil, nil, nil)
	dropped, droppedPeer := pipeConn(t)
	kept, keptPeer := pipeConn(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	du, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.tcpSocks[1] = &tcpSockNode{conn: dropped}
	s.tcpSocks[2] = &tcpSockNode{conn: kept}
	s.tcpSocks[3] = &tcpSockNode{listener: l}
	s.udpSocks[4] = &udpSockNode{pconn: u}
	s.udpSocks[5] = &udpSockNode{pconn: du}

	ctx := context.Background()
	for _, rep := range []uint32{1, 99} {
		if err := s.dropTCPSock(ctx, rep); err != nil {
			t.Fatal(err)
		}
	}
	for _, rep := range []uint32{5, 99} {
		if err := s.dropUDPSock(ctx, rep); err != nil {
			t.Fatal(err)
		}
	}
	if !closedByHost(t, droppedPeer) {
		t.Error("a dropped tcp-socket's connection is open")
	}
	if _, _, err := du.ReadFrom(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a dropped udp-socket reads %v", err)
	}

	s.closeAll()
	if !closedByHost(t, keptPeer) {
		t.Error("a kept tcp-socket's connection outlived its instance")
	}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a kept listener accepts: %v", err)
	}
	if _, _, err := u.ReadFrom(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a kept udp-socket reads %v", err)
	}
	if len(s.tcpSocks) != 0 || len(s.udpSocks) != 0 {
		t.Errorf("left %d tcp and %d udp sockets", len(s.tcpSocks), len(s.udpSocks))
	}
}
