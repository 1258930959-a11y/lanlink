//go:build !windows

package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Println("LanLink GUI is a Windows application. On this platform use: send, receive, test, discover.")
		return
	}
	ctx := context.Background()
	logger := func(s string) { fmt.Println(s) }
	switch os.Args[1] {
	case "receive":
		dir := "LanLink-Incoming"
		port := defaultPort
		if len(os.Args) > 2 {
			dir = os.Args[2]
		}
		if len(os.Args) > 3 {
			port, _ = strconv.Atoi(os.Args[3])
		}
		recv := newReceiver(dir, TransferOptions{Port: port, Logger: logger}, true)
		if err := recv.start(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "send":
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "usage: lanlink send <peer> <file-or-folder>...")
			os.Exit(2)
		}
		files, err := collectFiles(os.Args[3:], logger)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := sendFiles(ctx, os.Args[2], files, TransferOptions{Logger: logger}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "test":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: lanlink test <peer>")
			os.Exit(2)
		}
		hostname, err := testPeer(ctx, os.Args[2], defaultPort)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("OK:", hostname)
	case "discover":
		found, err := discoverReceivers(ctx, 2500*time.Millisecond)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, item := range found {
			fmt.Printf("%s:%d %s\n", item.IP, item.Port, item.Hostname)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown command:", os.Args[1])
		os.Exit(2)
	}
}
