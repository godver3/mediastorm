package handlers

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
)

// startTestSOCKS5 runs a no-auth SOCKS5 server that sends every CONNECT to target, so
// hostnames that do not resolve (provider.invalid) prove traffic went through the proxy.
func startTestSOCKS5(t *testing.T, target string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveTestSOCKS5(conn, target)
		}
	}()
	return listener.Addr().String()
}

func serveTestSOCKS5(conn net.Conn, target string) {
	defer conn.Close()
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 {
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, head[1])); err != nil {
		return
	}
	conn.Write([]byte{5, 0})
	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil || req[1] != 1 {
		return
	}
	var skip int
	switch req[3] {
	case 1:
		skip = 4
	case 4:
		skip = 16
	case 3:
		n := make([]byte, 1)
		if _, err := io.ReadFull(conn, n); err != nil {
			return
		}
		skip = int(n[0])
	default:
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, skip+2)); err != nil {
		return
	}
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()
	reply := []byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}
	binary.BigEndian.PutUint16(reply[8:], 0)
	conn.Write(reply)
	go io.Copy(upstream, conn)
	io.Copy(conn, upstream)
}
