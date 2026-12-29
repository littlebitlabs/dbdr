// Command faultproxy is a TCP proxy that injects one network fault, for
// dbdr's integration tests (scripts/integration.sh). It is a test tool:
// it listens on 127.0.0.1 only and is never part of a dbdr release.
//
//	faultproxy -listen=19010 -upstream=19003 -mode=drop-reply
//	faultproxy -listen=19010 -upstream=19003 -mode=cut-mid -after=20000000
//	faultproxy -listen=19010 -upstream=19001 -mode=http10
//
// Modes:
//
//	drop-reply  The first connection that carries an INSERT: the request is
//	            passed on whole, and the connection is closed when the
//	            server's reply starts. The server has stored every row; the
//	            client never learns it.
//	drop-copy   The same for PostgreSQL: the first connection that ends a
//	            COPY FROM STDIN.
//	drop-commit The same for the first COMMIT that a client sends on its own,
//	            after a statement that has created a large object.
//	cut-client  The first connection that has passed on -after bytes since a
//	            request with the text -on: the client's side is closed, and the
//	            server's stays open, as when a line is cut. The server's session
//	            goes on waiting for the rest. -on is lo_put (writes to a large
//	            object) if it is not given, and copy-done is the end of the
//	            rows of a COPY. A client that goes away without a word, on any
//	            connection, leaves the server's side open too.
//	cut-mid     The first connection that carries an INSERT: both sides are
//	            closed once -after request bytes have been passed on. The
//	            server has stored part of the rows.
//	http10      Every connection: the request line is rewritten to
//	            HTTP/1.0, as a reverse proxy with default settings does.
//	            The server then cannot use chunked encoding, so a response
//	            that fails part-way ends like a complete one.
//
// With -rename, the name that dbdr gives a PostgreSQL session is changed on the
// way, as a connection pooler may do.
//
// Every other connection passes through untouched. Each fault is logged
// to standard error.
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
)

func main() {
	listen := flag.Int("listen", 0, "port to listen on (127.0.0.1)")
	upstream := flag.Int("upstream", 0, "port to forward to (127.0.0.1)")
	mode := flag.String("mode", "", "drop-reply | drop-copy | drop-commit | cut-client | cut-mid | http10")
	after := flag.Int64("after", 0, "cut-mid, cut-client: request bytes to pass on before cutting")
	on := flag.String("on", "lo_put", "cut-client: the text, in lower case, that the bytes are counted from")
	rename := flag.Bool("rename", false, "change the names of dbdr's PostgreSQL sessions")
	flag.Parse()

	switch *mode {
	case "drop-reply", "drop-copy", "drop-commit", "http10":
	case "cut-mid", "cut-client":
		if *after <= 0 {
			fmt.Fprintf(os.Stderr, "faultproxy: -mode=%s needs -after\n", *mode)
			os.Exit(2)
		}
	default:
		fmt.Fprintln(os.Stderr, "faultproxy: -mode must be drop-reply, drop-copy, drop-commit, cut-client, cut-mid or http10")
		os.Exit(2)
	}
	if *listen == 0 || *upstream == 0 {
		fmt.Fprintln(os.Stderr, "faultproxy: -listen and -upstream are required")
		os.Exit(2)
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *listen))
	if err != nil {
		log.Fatalf("faultproxy: %v", err)
	}
	log.Printf("faultproxy: 127.0.0.1:%d -> 127.0.0.1:%d, mode %s", *listen, *upstream, *mode)

	p := &proxy{upstream: fmt.Sprintf("127.0.0.1:%d", *upstream), mode: *mode, after: *after, on: *on, rename: *rename}
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatalf("faultproxy: accept: %v", err)
		}
		go p.handle(c)
	}
}

type proxy struct {
	upstream string
	mode     string
	after    int64
	on       string
	rename   bool

	created atomic.Bool // drop-commit: a large object was created

	mu   sync.Mutex
	used bool // the one fault of drop-reply / drop-copy / cut-mid has been spent
}

// claim reports whether the request that starts in chunk is the one to
// break: the first INSERT this proxy sees. A client reuses a connection
// for several requests, so every chunk is looked at, not only the first
// of a connection.
func (p *proxy) claim(chunk []byte) bool {
	switch p.mode {
	case "drop-copy":
		// The CopyDone message.
		return bytes.HasSuffix(chunk, []byte{'c', 0, 0, 0, 4}) && p.spend()
	case "drop-commit":
		if bytes.Contains(chunk, []byte("lo_from_bytea")) {
			p.created.Store(true)
		}
		return p.created.Load() && bytes.Contains(chunk, []byte("COMMIT\x00")) && p.spend()
	case "cut-client":
		// Spent when it is cut: other requests can have the text too.
		if p.on == "copy-done" {
			return bytes.HasSuffix(chunk, []byte{'c', 0, 0, 0, 4})
		}
		return bytes.Contains(bytes.ToLower(chunk), []byte(p.on))
	case "drop-reply", "cut-mid":
	default:
		return false
	}
	head := chunk
	if len(head) > 600 {
		head = head[:600]
	}
	// In the address, that is: a question about INSERTs has it in its body.
	if !bytes.HasPrefix(head, []byte("POST ")) || !bytes.Contains(head, []byte("query=INSERT")) {
		return false
	}
	return p.spend()
}

// spend reports whether the one fault is still to be made, and takes it.
func (p *proxy) spend() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used {
		return false
	}
	p.used = true
	return true
}

func (p *proxy) handle(client net.Conn) {
	defer client.Close()
	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		log.Printf("faultproxy: dial upstream: %v", err)
		return
	}
	defer server.Close()

	buf := make([]byte, 64<<10)
	n, err := client.Read(buf)
	if err != nil {
		return
	}
	first := buf[:n]
	if p.mode == "cut-client" && len(first) == 16 && binary.BigEndian.Uint32(first[4:]) == 80877102 {
		return // a cancel request would not get through a line that was cut
	}
	if p.rename {
		first = bytes.Replace(first, []byte("application_name\x00dbdr"), []byte("application_name\x00pool"), 1)
	}
	if p.mode == "http10" {
		first = bytes.Replace(first, []byte(" HTTP/1.1\r\n"), []byte(" HTTP/1.0\r\n"), 1)
	}
	// faulty is set by the client->server side when it sees the request
	// to break, and read by the server->client side.
	var faulty atomic.Bool

	done := make(chan struct{}, 2)

	// client -> server
	go func() {
		defer func() { done <- struct{}{} }()
		sent := int64(0) // request bytes passed on since the fault was armed
		chunk := first
		for {
			if !faulty.Load() && p.claim(chunk) {
				faulty.Store(true)
			}
			if _, err := server.Write(chunk); err != nil {
				return
			}
			if faulty.Load() && (p.mode == "cut-mid" || p.mode == "cut-client") {
				sent += int64(len(chunk))
				if sent >= p.after && p.mode == "cut-client" && p.spend() {
					log.Printf("faultproxy: cut the client off after %d request bytes", sent)
					client.Close()
					select {} // the server's side stays open
				}
				if sent >= p.after && p.mode == "cut-mid" {
					log.Printf("faultproxy: cut the connection after %d request bytes", sent)
					client.Close()
					server.Close()
					return
				}
			}
			n, err := client.Read(buf)
			if err != nil {
				if p.mode == "cut-client" {
					select {}
				}
				if tcp, ok := server.(*net.TCPConn); ok {
					_ = tcp.CloseWrite()
				}
				return
			}
			chunk = buf[:n]
		}
	}()

	// server -> client
	go func() {
		defer func() { done <- struct{}{} }()
		reply := make([]byte, 64<<10)
		for {
			n, err := server.Read(reply)
			if n > 0 {
				if faulty.Load() && (p.mode == "drop-reply" || p.mode == "drop-copy" || p.mode == "drop-commit") {
					log.Printf("faultproxy: dropped the server's reply")
					client.Close()
					server.Close()
					return
				}
				if _, werr := client.Write(reply[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				if tcp, ok := client.(*net.TCPConn); ok {
					_ = tcp.CloseWrite()
				}
				return
			}
		}
	}()

	<-done
	<-done
}
