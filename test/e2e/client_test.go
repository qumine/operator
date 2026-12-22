//go:build e2e

package e2e

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// A minimal Java Edition client. It speaks just enough of the protocol to
// ping a server list entry and to ask to join, which is what wakes a world.

// protocolVersion is 1.21's. Gateway can hold it while a world starts.
const protocolVersion = 767

type status struct {
	Version     struct{ Name string }
	Description json.RawMessage
}

func varint(v int) []byte { return binary.AppendUvarint(nil, uint64(v)) }

func text(s string) []byte { return append(varint(len(s)), s...) }

func frame(id byte, fields ...[]byte) []byte {
	body := []byte{id}
	for _, f := range fields {
		body = append(body, f...)
	}
	return append(varint(len(body)), body...)
}

// handshake opens a connection for host. Next is 1 for status, 2 for login.
func handshake(host string, next int) []byte {
	return frame(0, varint(protocolVersion), text(host), []byte{0x63, 0xdd}, varint(next))
}

func readFrame(r *bufio.Reader) ([]byte, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, err
	}
	if n == 0 || n > 1<<20 {
		return nil, fmt.Errorf("frame of %d bytes", n)
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return b, err
}

func dial(addr string) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	return c, c.SetDeadline(time.Now().Add(15 * time.Second))
}

// ping reads the server list entry of host.
func ping(addr, host string) (status, error) {
	var out status
	c, err := dial(addr)
	if err != nil {
		return out, err
	}
	defer c.Close()
	if _, err := c.Write(append(handshake(host, 1), frame(0)...)); err != nil {
		return out, err
	}
	b, err := readFrame(bufio.NewReader(c))
	if err != nil {
		return out, err
	}
	n, size := binary.Uvarint(b[1:])
	if b[0] != 0 || size <= 0 || int(n) != len(b)-1-size {
		return out, errors.New("malformed status response")
	}
	return out, json.Unmarshal(b[1+size:], &out)
}

// join asks to log in to host and leaves after the first answer. It never
// authenticates, so it does not count as a player.
func join(addr, host string) error {
	c, err := dial(addr)
	if err != nil {
		return err
	}
	defer c.Close()
	login := frame(0, text("e2e_player"), make([]byte, 16))
	if _, err := c.Write(append(handshake(host, 2), login...)); err != nil {
		return err
	}
	_, err = readFrame(bufio.NewReader(c))
	return err
}
