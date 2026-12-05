package main

// adbprobe is a THROWAWAY verification tool: it speaks adb to a guest's adbd so a pod can prove the
// Android bootstrap works before the real CI stage runs. It is not part of the product.
//
//	adbprobe <host:port> root              restart adbd as root, print the answer
//	adbprobe <host:port> run <command>     run one shell command, print exit + output
//	adbprobe <host:port> rootrun <command> root, reconnect, then run
//	adbprobe <host:port> wait [secs]       wait until adbd answers a CNXN, then say so

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/easydev-org/easyvm/internal/adb"
)

func dial(addr string) (*adb.Client, string, int) {
	host, port := addr, 5555
	if i := strings.LastIndexByte(addr, ':'); i >= 0 {
		host = addr[:i]
		port, _ = strconv.Atoi(addr[i+1:])
	}
	c, err := adb.Dial(host, port, 20*time.Second)
	if err != nil {
		fmt.Println("dial:", err)
		os.Exit(2)
	}
	return c, host, port
}

func main() {
	if len(os.Args) < 3 {
		fmt.Println("usage: adbprobe <host:port> root|run|rootrun|wait [args]")
		os.Exit(1)
	}
	addr := os.Args[1]
	op := os.Args[2]

	switch op {
	case "wait":
		secs := 300
		if len(os.Args) > 3 {
			secs, _ = strconv.Atoi(os.Args[3])
		}
		deadline := time.Now().Add(time.Duration(secs) * time.Second)
		for time.Now().Before(deadline) {
			host, port := addr, 5555
			if i := strings.LastIndexByte(addr, ':'); i >= 0 {
				host = addr[:i]
				port, _ = strconv.Atoi(addr[i+1:])
			}
			if c, err := adb.Dial(host, port, 10*time.Second); err == nil {
				fmt.Println("adbd answers; banner:", c.Banner)
				c.Close()
				return
			}
			time.Sleep(5 * time.Second)
		}
		fmt.Println("adbd never answered")
		os.Exit(2)

	case "root":
		c, _, _ := dial(addr)
		r, err := c.Root(30 * time.Second)
		fmt.Printf("root: %q err=%v\n", r, err)
		c.Close()

	case "run":
		c, _, _ := dial(addr)
		out, code, err := c.Run(strings.Join(os.Args[3:], " "), 120*time.Second)
		fmt.Printf("code=%d err=%v\n%s\n", code, err, out)
		c.Close()

	case "rootrun":
		c, host, port := dial(addr)
		if r, err := c.Root(30 * time.Second); err != nil {
			fmt.Printf("root failed (continuing): %q %v\n", r, err)
		}
		time.Sleep(1 * time.Second)
		_ = c.Reconnect(host, port, 20*time.Second)
		time.Sleep(2 * time.Second)
		cmd := strings.Join(os.Args[3:], " ")
		out, code, err := c.Run(cmd, 180*time.Second)
		fmt.Printf("code=%d err=%v\n%s\n", code, err, out)
		c.Close()
	}
}
