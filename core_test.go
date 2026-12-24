package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func writeRandom(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.CopyN(f, rand.Reader, size); err != nil {
		t.Fatal(err)
	}
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func startTestReceiver(t *testing.T, dir string, port int, code string) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	recv := newReceiver(dir, TransferOptions{Port: port, Code: code}, false)
	go func() {
		_ = recv.start(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return cancel
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	t.Fatal("receiver did not start")
	return cancel
}

func TestFolderTransferResumeSkipRenameAndCode(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src", "资料包")
	writeRandom(t, filepath.Join(src, "big.bin"), 12*1024*1024+123)
	writeRandom(t, filepath.Join(src, "nested", "视频.mkv"), 2*1024*1024+7)
	if err := os.WriteFile(filepath.Join(src, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "dst")
	port := freePort(t)
	cancel := startTestReceiver(t, dst, port, "2468")
	defer cancel()

	files, err := collectFiles([]string{src}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := sendFiles(ctx, "127.0.0.1", files, TransferOptions{Port: port, Code: "0000"}); err == nil {
		t.Fatal("wrong pairing code should fail")
	}
	if err := sendFiles(ctx, "127.0.0.1", files, TransferOptions{Port: port, Code: "2468"}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"big.bin", filepath.Join("nested", "视频.mkv"), "empty.txt"} {
		if fileSHA(t, filepath.Join(src, rel)) != fileSHA(t, filepath.Join(dst, "资料包", rel)) {
			t.Fatalf("hash mismatch for %s", rel)
		}
	}

	// Resume from .part.
	resumeSrc := filepath.Join(root, "resume.bin")
	writeRandom(t, resumeSrc, 10*1024*1024+999)
	resumeDst := filepath.Join(root, "dst-resume")
	if err := os.MkdirAll(resumeDst, 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(resumeSrc)
	if err != nil {
		t.Fatal(err)
	}
	partPath := filepath.Join(resumeDst, "resume.bin.part")
	srcFile, err := os.Open(resumeSrc)
	if err != nil {
		t.Fatal(err)
	}
	partFile, err := os.Create(partPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(partFile, srcFile, 5*1024*1024); err != nil {
		t.Fatal(err)
	}
	partFile.Close()
	srcFile.Close()
	fingerprint, err := fingerprintFile(resumeSrc, info.Size(), info.ModTime().UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	sidecar, _ := json.Marshal(sidecarData{
		Version: protocolVersion, RelativePath: "resume.bin", Size: info.Size(),
		MtimeNs: strconv.FormatInt(info.ModTime().UnixNano(), 10), Fingerprint: fingerprint,
	})
	if err := os.WriteFile(filepath.Join(resumeDst, "resume.bin.part.json"), sidecar, 0o644); err != nil {
		t.Fatal(err)
	}
	port2 := freePort(t)
	cancel2 := startTestReceiver(t, resumeDst, port2, "")
	defer cancel2()
	resumeFiles, err := collectFiles([]string{resumeSrc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := sendFiles(ctx, "127.0.0.1", resumeFiles, TransferOptions{Port: port2}); err != nil {
		t.Fatal(err)
	}
	if fileSHA(t, resumeSrc) != fileSHA(t, filepath.Join(resumeDst, "resume.bin")) {
		t.Fatal("resume hash mismatch")
	}
	if _, err := os.Stat(partPath); !os.IsNotExist(err) {
		t.Fatal(".part should be removed after resume")
	}

	// Identical file is skipped, then a different same-size file is renamed.
	if err := sendFiles(ctx, "127.0.0.1", resumeFiles, TransferOptions{Port: port2}); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(resumeDst, "resume.bin")
	f, err := os.OpenFile(victim, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	one := []byte{0}
	if _, err := f.ReadAt(one, 0); err != nil {
		t.Fatal(err)
	}
	one[0] ^= 0xff
	if _, err := f.WriteAt(one, 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := sendFiles(ctx, "127.0.0.1", resumeFiles, TransferOptions{Port: port2}); err != nil {
		t.Fatal(err)
	}
	renamed := filepath.Join(resumeDst, "resume (1).bin")
	if fileSHA(t, resumeSrc) != fileSHA(t, renamed) {
		t.Fatal("renamed file hash mismatch")
	}
}
