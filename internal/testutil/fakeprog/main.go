// Command fakeprog stands in for the programs potluck-agent runs, chosen by
// the base name it is started as:
//
//   - a name containing "exporter" (node_exporter, nvidia_gpu_exporter):
//     serves the file FAKEPROG_FIXTURE at /metrics on --web.listen-address.
//   - anything else (rpc-server): a fake llama rpc-server. It prints the
//     upstream start lines, listens on --host/-H and --port/-p, accepts one
//     client at a time and holds the connection until the client closes it.
//
// Environment (rpc-server mode):
//
//	FAKEPROG_PRINT_ENV      comma-separated names; print "env NAME=value" for each at start
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	name := strings.ToLower(filepath.Base(os.Args[0]))
	if strings.Contains(name, "exporter") {
		exporter()
		return
	}
	rpc()
}

func flagValue(args []string, names ...string) string {
	for i := 0; i < len(args); i++ {
		for _, n := range names {
			if args[i] == n && i+1 < len(args) {
				return args[i+1]
			}
			if strings.HasPrefix(args[i], n+"=") {
				return strings.TrimPrefix(args[i], n+"=")
			}
		}
	}
	return ""
}

func exporter() {
	addr := flagValue(os.Args[1:], "--web.listen-address")
	if addr == "" {
		fmt.Fprintln(os.Stderr, "missing --web.listen-address")
		os.Exit(2)
	}
	fixture := os.Getenv("FAKEPROG_FIXTURE")
	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile(fixture)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Write(b)
	})
	fmt.Fprintln(os.Stderr, "listening on", addr)
	if err := http.ListenAndServe(addr, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func rpc() {
	args := os.Args[1:]
	host := flagValue(args, "--host", "-H")
	if host == "" {
		host = "127.0.0.1"
	}
	port := flagValue(args, "--port", "-p")
	if port == "" {
		port = "50052"
	}
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	go func() {
		fmt.Println("terminating on", <-sigs)
		os.Exit(0)
	}()
	for _, name := range strings.Split(os.Getenv("FAKEPROG_PRINT_ENV"), ",") {
		if name != "" {
			fmt.Printf("env %s=%s\n", name, os.Getenv(name))
		}
	}
	fmt.Println("Starting RPC server v3.0.0")
	fmt.Printf("  endpoint       : %s:%s\n", host, port)
	l, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		fmt.Println("bind failed:", err)
		os.Exit(1)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			continue
		}
		fmt.Println("Accepted client connection")
		io.Copy(io.Discard, c) // hold until the client closes
		c.Close()
		fmt.Println("Client connection closed")
	}
}
