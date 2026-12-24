//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func headlessLogger() Logger {
	logPath := os.Getenv("LANLINK_LOG")
	return func(message string) {
		line := fmt.Sprintf("[%s] %s\n", time.Now().Format("15:04:05"), message)
		fmt.Print(line)
		if logPath != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				_, _ = f.WriteString(line)
				f.Close()
			}
		}
	}
}

func parseCodeArg(value string) string {
	if value == "-" {
		return ""
	}
	return value
}

// Diagnostic modes, used for automated testing in a simulated Windows
// environment. They exercise the same transfer core as the GUI.
func runHeadless(args []string) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	logger := headlessLogger()
	switch args[0] {
	case "--headless-receive":
		// LanLink.exe --headless-receive <dir> <port> <code|->
		if len(args) < 4 {
			logger("usage: LanLink.exe --headless-receive <dir> <port> <code|->")
			return 2, true
		}
		port, err := strconv.Atoi(args[2])
		if err != nil {
			logger("invalid port: " + args[2])
			return 2, true
		}
		recv := newReceiver(args[1], TransferOptions{
			Port: port, Code: parseCodeArg(args[3]), Logger: logger,
		}, true)
		if err := recv.start(context.Background()); err != nil {
			logger("receiver failed: " + err.Error())
			return 1, true
		}
		return 0, true
	case "--headless-send":
		// LanLink.exe --headless-send <peer> <port> <code|-> <file-or-folder>...
		if len(args) < 5 {
			logger("usage: LanLink.exe --headless-send <peer> <port> <code|-> <file-or-folder>...")
			return 2, true
		}
		port, err := strconv.Atoi(args[2])
		if err != nil {
			logger("invalid port: " + args[2])
			return 2, true
		}
		files, err := collectFiles(args[4:], logger)
		if err != nil {
			logger("collect failed: " + err.Error())
			return 1, true
		}
		if err := sendFiles(context.Background(), args[1], files, TransferOptions{
			Port: port, Code: parseCodeArg(args[3]), Logger: logger,
		}); err != nil {
			logger("send failed: " + err.Error())
			return 1, true
		}
		logger("HEADLESS SEND OK")
		return 0, true
	case "--selftest":
		// LanLink.exe --selftest <workdir>
		workdir := "LanLink-SelfTest"
		if len(args) > 1 {
			workdir = args[1]
		}
		if err := runSelfTest(workdir, logger); err != nil {
			logger("SELFTEST FAILED: " + err.Error())
			_ = os.MkdirAll(workdir, 0o755)
			_ = os.WriteFile(filepath.Join(workdir, "selftest-result.txt"),
				[]byte("FAILED: "+err.Error()+"\n"), 0o644)
			return 1, true
		}
		logger("SELFTEST OK")
		return 0, true
	}
	return 0, false
}

func runSelfTest(workdir string, logger Logger) error {
	srcDir := filepath.Join(workdir, "src")
	dstDir := filepath.Join(workdir, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	// 24 MiB deterministic test file plus a nested Chinese-named file.
	bigPath := filepath.Join(srcDir, "big.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		return err
	}
	buf := make([]byte, 1024*1024)
	for i := range buf {
		buf[i] = byte((i*31 + 7) % 251)
	}
	for i := 0; i < 24; i++ {
		buf[0] = byte(i)
		if _, err := f.Write(buf); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	nestedDir := filepath.Join(srcDir, "资料")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(nestedDir, "说明.txt"),
		[]byte("LanLink self test\n"), 0o644); err != nil {
		return err
	}

	const port = 50321
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recv := newReceiver(dstDir, TransferOptions{Port: port, Code: "2468", Logger: logger}, false)
	go func() { _ = recv.start(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := testPeer(ctx, "127.0.0.1", port); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("receiver did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	files, err := collectFiles([]string{srcDir}, logger)
	if err != nil {
		return err
	}
	if err := sendFiles(ctx, "127.0.0.1", files, TransferOptions{
		Port: port, Code: "2468", Logger: logger,
	}); err != nil {
		return err
	}
	for _, rel := range []string{"big.bin", filepath.Join("资料", "说明.txt")} {
		srcHash, err := hashFileHex(filepath.Join(srcDir, rel))
		if err != nil {
			return err
		}
		dstHash, err := hashFileHex(filepath.Join(dstDir, "src", rel))
		if err != nil {
			return err
		}
		if srcHash != dstHash {
			return fmt.Errorf("hash mismatch for %s", rel)
		}
		logger("verified " + rel + " sha256=" + dstHash)
	}
	return os.WriteFile(filepath.Join(workdir, "selftest-result.txt"),
		[]byte("OK\n"), 0o644)
}

func hashFileHex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
