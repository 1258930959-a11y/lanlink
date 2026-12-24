package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	appName         = "LanLink"
	protocolVersion = 1
	defaultPort     = 50001
	discoveryPort   = 50002
	discoveryMagic  = "LANLINK_DISCOVER_V1"
	headerMax       = 1024 * 1024
	resumeAlign     = 4 * 1024 * 1024
)

var roleIPs = map[string]string{"A": "192.168.50.1", "B": "192.168.50.2"}
var peerIPs = map[string]string{"A": "192.168.50.2", "B": "192.168.50.1"}

type Logger func(string)

type ProgressInfo struct {
	Phase      string
	Label      string
	Done       int64
	Total      int64
	Speed      float64
	ETASeconds float64
	FileIndex  int
	FileCount  int
}

type ProgressFunc func(ProgressInfo)

type TransferOptions struct {
	Port       int
	Code       string
	BufferSize int
	Logger     Logger
	Progress   ProgressFunc
}

func (o TransferOptions) normalized() TransferOptions {
	if o.Port <= 0 {
		o.Port = defaultPort
	}
	if o.BufferSize <= 0 {
		o.BufferSize = 4 * 1024 * 1024
	}
	if o.Logger == nil {
		o.Logger = func(string) {}
	}
	if o.Progress == nil {
		o.Progress = func(ProgressInfo) {}
	}
	return o
}

type FileEntry struct {
	Source string
	Rel    string
	Size   int64
}

type controlMessage struct {
	Type         string `json:"type"`
	Protocol     int    `json:"protocol,omitempty"`
	Token        string `json:"token,omitempty"`
	Client       string `json:"client,omitempty"`
	Server       string `json:"server,omitempty"`
	Hostname     string `json:"hostname,omitempty"`
	App          string `json:"app,omitempty"`
	Version      int    `json:"version,omitempty"`
	Port         int    `json:"port,omitempty"`
	RelativePath string `json:"relative_path,omitempty"`
	Size         int64  `json:"size,omitempty"`
	MtimeNs      string `json:"mtime_ns,omitempty"`
	Fingerprint  string `json:"fingerprint,omitempty"`
	ForceUnique  bool   `json:"force_unique,omitempty"`
	Offset       int64  `json:"offset,omitempty"`
	Existing     bool   `json:"existing,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Status       string `json:"status,omitempty"`
	Path         string `json:"path,omitempty"`
	Message      string `json:"message,omitempty"`
}

func humanBytes(value float64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	size := value
	for i, unit := range units {
		if size < 1024 || i == len(units)-1 {
			if unit == "B" {
				return fmt.Sprintf("%d B", int64(size))
			}
			return fmt.Sprintf("%.2f %s", size, unit)
		}
		size /= 1024
	}
	return fmt.Sprintf("%.2f PB", size)
}

func humanDuration(seconds float64) string {
	if seconds < 0 || seconds != seconds {
		return "--:--"
	}
	total := int(seconds)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

type progressReporter struct {
	fn        ProgressFunc
	phase     string
	label     string
	total     int64
	already   int64
	baseDone  int64
	baseTotal int64
	fileIndex int
	fileCount int
	start     time.Time
	last      time.Time
}

func newProgressReporter(fn ProgressFunc, phase, label string, total, already, baseDone, baseTotal int64, fileIndex, fileCount int) *progressReporter {
	return &progressReporter{
		fn: fn, phase: phase, label: label, total: total, already: already,
		baseDone: baseDone, baseTotal: baseTotal, fileIndex: fileIndex, fileCount: fileCount,
		start: time.Now(),
	}
}

func (p *progressReporter) update(done int64, force bool) {
	now := time.Now()
	if !force && now.Sub(p.last) < 250*time.Millisecond {
		return
	}
	p.last = now
	elapsed := now.Sub(p.start).Seconds()
	if elapsed < 0.001 {
		elapsed = 0.001
	}
	moved := done - p.already
	if moved < 0 {
		moved = 0
	}
	speed := float64(moved) / elapsed
	overallDone := p.baseDone + done
	overallTotal := p.baseTotal
	if overallTotal <= 0 {
		overallTotal = p.total
	}
	eta := 0.0
	if speed > 0 && overallDone < overallTotal {
		eta = float64(overallTotal-overallDone) / speed
	}
	p.fn(ProgressInfo{
		Phase: p.phase, Label: p.label, Done: overallDone, Total: overallTotal,
		Speed: speed, ETASeconds: eta, FileIndex: p.fileIndex, FileCount: p.fileCount,
	})
}

func sendJSON(ctx context.Context, conn net.Conn, msg controlMessage) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(payload) > headerMax {
		return errors.New("control message too large")
	}
	buf := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(payload)))
	copy(buf[4:], payload)
	return writeFull(ctx, conn, buf)
}

func writeFull(ctx context.Context, conn net.Conn, buf []byte) error {
	for len(buf) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		n, err := conn.Write(buf)
		if n > 0 {
			buf = buf[n:]
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() && ctx.Err() == nil {
				continue
			}
			return err
		}
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return nil
}

func readFull(ctx context.Context, conn net.Conn, buf []byte) error {
	for len(buf) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, err := conn.Read(buf)
		if n > 0 {
			buf = buf[n:]
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() && ctx.Err() == nil {
				continue
			}
			return err
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	return nil
}

func recvJSON(ctx context.Context, conn net.Conn) (controlMessage, error) {
	var msg controlMessage
	header := make([]byte, 4)
	if err := readFull(ctx, conn, header); err != nil {
		return msg, err
	}
	length := binary.BigEndian.Uint32(header)
	if length == 0 || length > headerMax {
		return msg, fmt.Errorf("invalid control message length: %d", length)
	}
	payload := make([]byte, length)
	if err := readFull(ctx, conn, payload); err != nil {
		return msg, err
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		return msg, fmt.Errorf("invalid control message: %w", err)
	}
	return msg, nil
}

func tuneConn(conn net.Conn, bufferSize int) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(bufferSize)
		_ = tcp.SetWriteBuffer(bufferSize)
		_ = tcp.SetNoDelay(false)
	}
}

func dialPeer(ctx context.Context, peer string, port, bufferSize int) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(peer, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	tuneConn(conn, bufferSize)
	return conn, nil
}

func fingerprintFile(filePath string, size, mtimeNs int64) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%d|%d|", size, mtimeNs)
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	const sample = 1024 * 1024
	first := size
	if first > sample {
		first = sample
	}
	if first > 0 {
		if _, err := io.CopyN(h, f, first); err != nil {
			return "", err
		}
	}
	if size > sample {
		if _, err := f.Seek(size-sample, io.SeekStart); err != nil {
			return "", err
		}
		if _, err := io.CopyN(h, f, sample); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashPrefix(ctx context.Context, f *os.File, count int64, h hash.Hash, bufferSize int, reporter *progressReporter) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, bufferSize)
	var done int64
	remaining := count
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		toRead := int64(len(buf))
		if remaining < toRead {
			toRead = remaining
		}
		n, err := f.Read(buf[:toRead])
		if n > 0 {
			h.Write(buf[:n])
			done += int64(n)
			remaining -= int64(n)
			if reporter != nil && count >= 64*1024*1024 {
				reporter.update(done, false)
			}
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	if reporter != nil && count >= 64*1024*1024 {
		reporter.update(done, true)
	}
	return nil
}

func collectFiles(paths []string, logger Logger) ([]FileEntry, error) {
	if logger == nil {
		logger = func(string) {}
	}
	var files []FileEntry
	for _, raw := range paths {
		clean := strings.Trim(strings.TrimSpace(raw), "\"")
		if clean == "" {
			continue
		}
		info, err := os.Lstat(clean)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			logger("跳过链接文件：" + clean)
			continue
		}
		if info.Mode().IsRegular() {
			files = append(files, FileEntry{Source: clean, Rel: filepath.Base(clean), Size: info.Size()})
			continue
		}
		if !info.IsDir() {
			logger("跳过不支持的路径：" + clean)
			continue
		}
		root, err := filepath.Abs(clean)
		if err != nil {
			return nil, err
		}
		rootName := filepath.Base(root)
		found := 0
		err = filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			if !fi.Mode().IsRegular() {
				return nil
			}
			relInside, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			rel := path.Join(rootName, filepath.ToSlash(relInside))
			files = append(files, FileEntry{Source: p, Rel: rel, Size: fi.Size()})
			found++
			return nil
		})
		if err != nil {
			return nil, err
		}
		if found == 0 {
			logger("警告：文件夹中没有文件：" + clean)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Rel < files[j].Rel })
	return files, nil
}

func safeRelativeParts(rel string) ([]string, error) {
	if rel == "" || strings.ContainsRune(rel, '\x00') || strings.Contains(rel, "\\") {
		return nil, errors.New("invalid relative path")
	}
	if path.IsAbs(rel) {
		return nil, errors.New("absolute paths are not allowed")
	}
	parts := strings.Split(rel, "/")
	reserved := map[string]bool{"CON": true, "PRN": true, "AUX": true, "NUL": true}
	for i := 1; i <= 9; i++ {
		reserved[fmt.Sprintf("COM%d", i)] = true
		reserved[fmt.Sprintf("LPT%d", i)] = true
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, errors.New("invalid relative path")
		}
		if strings.ContainsAny(part, "<>:\"|?*") {
			return nil, fmt.Errorf("filename is not valid on Windows: %s", part)
		}
		for _, r := range part {
			if r < 32 {
				return nil, fmt.Errorf("filename contains control characters: %s", part)
			}
		}
		if strings.TrimRight(part, " .") != part {
			return nil, fmt.Errorf("filename ends with space/dot: %s", part)
		}
		base := strings.ToUpper(strings.Split(part, ".")[0])
		if reserved[base] {
			return nil, fmt.Errorf("reserved Windows filename: %s", part)
		}
	}
	if strings.Contains(parts[0], ":") {
		return nil, errors.New("drive paths are not allowed")
	}
	return parts, nil
}

type sidecarData struct {
	Version      int    `json:"version"`
	RelativePath string `json:"relative_path"`
	Size         int64  `json:"size"`
	MtimeNs      string `json:"mtime_ns"`
	Fingerprint  string `json:"fingerprint"`
}

type receiveTarget struct {
	Final             string
	Part              string
	Sidecar           string
	Offset            int64
	CandidateExisting bool
	DiscardPart       bool
}

func candidatePath(final string, index int) string {
	if index == 0 {
		return final
	}
	ext := filepath.Ext(final)
	stem := strings.TrimSuffix(final, ext)
	return fmt.Sprintf("%s (%d)%s", stem, index, ext)
}

func readSidecar(sidecar string) (*sidecarData, error) {
	data, err := os.ReadFile(sidecar)
	if err != nil {
		return nil, err
	}
	var meta sidecarData
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func writeSidecar(sidecar string, meta sidecarData) error {
	if err := os.MkdirAll(filepath.Dir(sidecar), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := sidecar + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, sidecar)
}

func chooseTarget(destination, rel string, size, mtimeNs int64, fingerprint string, forceUnique bool) (receiveTarget, error) {
	parts, err := safeRelativeParts(rel)
	if err != nil {
		return receiveTarget{}, err
	}
	finalBase := filepath.Join(append([]string{destination}, parts...)...)
	if err := os.MkdirAll(filepath.Dir(finalBase), 0o755); err != nil {
		return receiveTarget{}, err
	}
	for index := 0; index < 1000; index++ {
		final := candidatePath(finalBase, index)
		if info, err := os.Stat(final); err == nil {
			if info.Mode().IsRegular() && !forceUnique && info.Size() == size {
				return receiveTarget{
					Final: final, Part: final + ".part", Sidecar: final + ".part.json",
					Offset: size, CandidateExisting: true,
				}, nil
			}
			continue
		} else if !os.IsNotExist(err) {
			return receiveTarget{}, err
		}
		part := final + ".part"
		sidecar := final + ".part.json"
		var offset int64
		discard := false
		if info, err := os.Stat(part); err == nil && info.Mode().IsRegular() {
			meta, metaErr := readSidecar(sidecar)
			matches := metaErr == nil && meta.Size == size &&
				meta.MtimeNs == strconv.FormatInt(mtimeNs, 10) &&
				meta.Fingerprint == fingerprint
			if matches {
				offset = info.Size()
				if offset > size {
					offset = size
				}
				if offset < size {
					offset -= offset % resumeAlign
				}
			} else {
				discard = true
			}
		}
		return receiveTarget{
			Final: final, Part: part, Sidecar: sidecar,
			Offset: offset, DiscardPart: discard,
		}, nil
	}
	return receiveTarget{}, errors.New("too many files with the same name")
}

func sendOneFile(ctx context.Context, conn net.Conn, entry FileEntry, opts TransferOptions, baseDone, totalAll int64, fileIndex, fileCount int) error {
	info, err := os.Stat(entry.Source)
	if err != nil {
		return err
	}
	size := info.Size()
	mtimeNs := info.ModTime().UnixNano()
	fingerprint, err := fingerprintFile(entry.Source, size, mtimeNs)
	if err != nil {
		return err
	}
	forceUnique := false
	for attempt := 0; attempt < 3; attempt++ {
		if err := sendJSON(ctx, conn, controlMessage{
			Type: "file", RelativePath: entry.Rel, Size: size,
			MtimeNs: strconv.FormatInt(mtimeNs, 10), Fingerprint: fingerprint,
			ForceUnique: forceUnique,
		}); err != nil {
			return err
		}
		response, err := recvJSON(ctx, conn)
		if err != nil {
			return err
		}
		if response.Type == "error" {
			return fmt.Errorf("receiver rejected %s: %s", entry.Rel, response.Message)
		}
		if response.Type != "ready" {
			return fmt.Errorf("unexpected receiver response: %s", response.Type)
		}
		offset := response.Offset
		if offset < 0 || offset > size {
			return fmt.Errorf("invalid resume offset: %d", offset)
		}
		if response.Existing && offset == size {
			opts.Logger("正在校验对方已有文件：" + entry.Rel)
		} else if offset > 0 {
			opts.Logger(fmt.Sprintf("断点续传 %s：从 %s / %s 继续", entry.Rel, humanBytes(float64(offset)), humanBytes(float64(size))))
		}

		h := sha256.New()
		f, err := os.Open(entry.Source)
		if err != nil {
			return err
		}
		reporter := newProgressReporter(opts.Progress, "send", entry.Rel, size, offset, baseDone, totalAll, fileIndex, fileCount)
		if offset > 0 {
			verifyReporter := newProgressReporter(opts.Progress, "verify", "校验源文件 "+entry.Rel, offset, 0, baseDone, totalAll, fileIndex, fileCount)
			err = hashPrefix(ctx, f, offset, h, opts.BufferSize, verifyReporter)
			if err != nil {
				f.Close()
				return err
			}
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return err
		}
		buf := make([]byte, opts.BufferSize)
		remaining := size - offset
		done := offset
		reporter.update(done, true)
		for remaining > 0 {
			if err := ctx.Err(); err != nil {
				f.Close()
				return err
			}
			toRead := int64(len(buf))
			if remaining < toRead {
				toRead = remaining
			}
			n, readErr := f.Read(buf[:toRead])
			if n > 0 {
				if err := writeFull(ctx, conn, buf[:n]); err != nil {
					f.Close()
					return err
				}
				h.Write(buf[:n])
				done += int64(n)
				remaining -= int64(n)
				reporter.update(done, false)
			}
			if readErr != nil {
				f.Close()
				if readErr == io.EOF {
					return io.ErrUnexpectedEOF
				}
				return readErr
			}
			if n == 0 {
				f.Close()
				return io.ErrUnexpectedEOF
			}
		}
		f.Close()
		reporter.update(done, true)
		if err := sendJSON(ctx, conn, controlMessage{
			Type: "file_end", SHA256: hex.EncodeToString(h.Sum(nil)),
		}); err != nil {
			return err
		}
		result, err := recvJSON(ctx, conn)
		if err != nil {
			return err
		}
		switch result.Type {
		case "done":
			opts.Logger(fmt.Sprintf("对方已确认：%s（%s）", entry.Rel, result.Status))
			return nil
		case "retry_unique":
			forceUnique = true
			continue
		case "error":
			return fmt.Errorf("transfer failed for %s: %s", entry.Rel, result.Message)
		default:
			return fmt.Errorf("unexpected receiver result: %s", result.Type)
		}
	}
	return fmt.Errorf("transfer failed after retries: %s", entry.Rel)
}

func sendFiles(ctx context.Context, peer string, files []FileEntry, opts TransferOptions) error {
	opts = opts.normalized()
	if len(files) == 0 {
		return errors.New("no files to send")
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	opts.Logger(fmt.Sprintf("文件数：%d，总大小：%s", len(files), humanBytes(float64(total))))
	opts.Logger(fmt.Sprintf("正在连接 %s:%d ...", peer, opts.Port))
	conn, err := dialPeer(ctx, peer, opts.Port, opts.BufferSize)
	if err != nil {
		return err
	}
	defer conn.Close()
	hostname, _ := os.Hostname()
	if err := sendJSON(ctx, conn, controlMessage{
		Type: "hello", Protocol: protocolVersion, Token: opts.Code, Client: hostname,
	}); err != nil {
		return err
	}
	hello, err := recvJSON(ctx, conn)
	if err != nil {
		return err
	}
	if hello.Type != "hello_ok" {
		msg := hello.Message
		if msg == "" {
			msg = hello.Type
		}
		return fmt.Errorf("receiver refused connection: %s", msg)
	}
	opts.Logger("已连接到 " + hello.Server)
	var baseDone int64
	for i, entry := range files {
		if err := sendOneFile(ctx, conn, entry, opts, baseDone, total, i+1, len(files)); err != nil {
			return err
		}
		baseDone += entry.Size
	}
	_ = sendJSON(ctx, conn, controlMessage{Type: "bye"})
	_, _ = recvJSON(ctx, conn)
	opts.Logger("全部文件已传输并通过 SHA-256 校验。")
	return nil
}

type receiver struct {
	dir        string
	opts       TransferOptions
	discovery  bool
	listener   net.Listener
	udpConn    *net.UDPConn
	mu         sync.Mutex
	fileMu     sync.Mutex
	clients    map[net.Conn]struct{}
	completed  int64
	fileIndex  int
	listenAddr string
}

func newReceiver(dir string, opts TransferOptions, discovery bool) *receiver {
	return &receiver{
		dir: dir, opts: opts.normalized(), discovery: discovery,
		clients: make(map[net.Conn]struct{}),
	}
}

func localRoleIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	found := map[string]bool{}
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil {
			found[ip.String()] = true
		}
	}
	for _, ip := range []string{roleIPs["A"], roleIPs["B"]} {
		if found[ip] {
			return ip
		}
	}
	return ""
}

func (r *receiver) start(ctx context.Context) error {
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return err
	}
	bindIP := localRoleIP()
	address := net.JoinHostPort(bindIP, strconv.Itoa(r.opts.Port))
	listener, err := net.Listen("tcp", address)
	if err != nil && bindIP != "" {
		listener, err = net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(r.opts.Port)))
	}
	if err != nil {
		return err
	}
	r.listener = listener
	r.listenAddr = listener.Addr().String()
	if r.discovery {
		go r.discoveryResponder(ctx)
	}
	r.opts.Logger("LanLink 接收端已就绪，监听 " + r.listenAddr)
	r.opts.Logger("保存到：" + r.dir)
	go func() {
		<-ctx.Done()
		r.stop()
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		tuneConn(conn, r.opts.BufferSize)
		r.mu.Lock()
		r.clients[conn] = struct{}{}
		r.mu.Unlock()
		go func(c net.Conn) {
			defer func() {
				r.mu.Lock()
				delete(r.clients, c)
				r.mu.Unlock()
				c.Close()
			}()
			if err := r.handleClient(ctx, c); err != nil && ctx.Err() == nil {
				r.opts.Logger("会话结束（出错）：" + err.Error())
				r.opts.Logger("已接收部分会保留为 .part，发送方重新发送即可续传。")
			}
		}(conn)
	}
}

func (r *receiver) stop() {
	if r.listener != nil {
		r.listener.Close()
	}
	if r.udpConn != nil {
		r.udpConn.Close()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for conn := range r.clients {
		conn.Close()
	}
}

func (r *receiver) discoveryResponder(ctx context.Context) {
	addr := &net.UDPAddr{Port: discoveryPort}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		r.opts.Logger("警告：UDP 自动发现启动失败：" + err.Error())
		return
	}
	r.udpConn = conn
	defer conn.Close()
	hostname, _ := os.Hostname()
	response, _ := json.Marshal(controlMessage{
		Type: "discover", App: appName, Version: protocolVersion,
		Hostname: hostname, Port: r.opts.Port,
	})
	buf := make([]byte, 2048)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		n, remote, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if strings.TrimSpace(string(buf[:n])) == discoveryMagic {
			_, _ = conn.WriteToUDP(response, remote)
		}
	}
}

func (r *receiver) handleClient(ctx context.Context, conn net.Conn) error {
	first, err := recvJSON(ctx, conn)
	if err != nil {
		return err
	}
	hostname, _ := os.Hostname()
	if first.Type == "ping" {
		return sendJSON(ctx, conn, controlMessage{
			Type: "pong", App: appName, Version: protocolVersion, Hostname: hostname,
		})
	}
	if first.Type != "hello" || first.Protocol != protocolVersion {
		_ = sendJSON(ctx, conn, controlMessage{Type: "error", Message: "unsupported protocol"})
		return errors.New("unsupported protocol")
	}
	if r.opts.Code != "" && !hmac.Equal([]byte(first.Token), []byte(r.opts.Code)) {
		_ = sendJSON(ctx, conn, controlMessage{Type: "error", Message: "wrong pairing code"})
		return errors.New("wrong pairing code")
	}
	r.opts.Logger(fmt.Sprintf("已连接：%s（%s）", conn.RemoteAddr().String(), first.Client))
	if err := sendJSON(ctx, conn, controlMessage{
		Type: "hello_ok", Protocol: protocolVersion, Server: hostname,
	}); err != nil {
		return err
	}
	for {
		msg, err := recvJSON(ctx, conn)
		if err != nil {
			return err
		}
		switch msg.Type {
		case "file":
			if err := r.handleFile(ctx, conn, msg); err != nil {
				return err
			}
		case "bye":
			return sendJSON(ctx, conn, controlMessage{Type: "bye_ok"})
		default:
			if err := sendJSON(ctx, conn, controlMessage{
				Type: "error", Message: "unknown message: " + msg.Type,
			}); err != nil {
				return err
			}
		}
	}
}

func freeDiskSpace(dir string) (int64, bool) {
	// Implemented per-platform in disk_*.go.
	return platformFreeDiskSpace(dir)
}

func (r *receiver) handleFile(ctx context.Context, conn net.Conn, msg controlMessage) error {
	r.fileMu.Lock()
	defer r.fileMu.Unlock()
	mtimeNs, parseErr := strconv.ParseInt(msg.MtimeNs, 10, 64)
	if parseErr != nil || msg.Size < 0 || len(msg.Fingerprint) != 64 {
		return sendJSON(ctx, conn, controlMessage{Type: "error", Message: "invalid file metadata"})
	}
	target, err := chooseTarget(r.dir, msg.RelativePath, msg.Size, mtimeNs, msg.Fingerprint, msg.ForceUnique)
	if err != nil {
		return sendJSON(ctx, conn, controlMessage{Type: "error", Message: err.Error()})
	}
	if !target.CandidateExisting {
		if free, ok := freeDiskSpace(r.dir); ok {
			needed := msg.Size - target.Offset
			if free < needed {
				return sendJSON(ctx, conn, controlMessage{
					Type: "error",
					Message: fmt.Sprintf("not enough disk space: need %s, free %s",
						humanBytes(float64(needed)), humanBytes(float64(free))),
				})
			}
		}
		if target.DiscardPart {
			if _, err := os.Stat(target.Part); err == nil {
				old := target.Part + ".old-" + time.Now().Format("20060102-150405")
				if err := os.Rename(target.Part, old); err != nil {
					return sendJSON(ctx, conn, controlMessage{Type: "error", Message: err.Error()})
				}
				r.opts.Logger("旧的 .part 与本次文件不匹配，已保留为：" + old)
			}
		}
		if err := writeSidecar(target.Sidecar, sidecarData{
			Version: protocolVersion, RelativePath: msg.RelativePath, Size: msg.Size,
			MtimeNs: msg.MtimeNs, Fingerprint: msg.Fingerprint,
		}); err != nil {
			return sendJSON(ctx, conn, controlMessage{Type: "error", Message: err.Error()})
		}
	}

	r.fileIndex++
	fileIndex := r.fileIndex
	baseDone := r.completed
	baseTotal := r.completed + msg.Size
	r.opts.Logger(fmt.Sprintf("接收：%s（%s），续传偏移 %s",
		msg.RelativePath, humanBytes(float64(msg.Size)), humanBytes(float64(target.Offset))))
	if err := sendJSON(ctx, conn, controlMessage{
		Type: "ready", Offset: target.Offset, Existing: target.CandidateExisting,
	}); err != nil {
		return err
	}

	h := sha256.New()
	if target.CandidateExisting {
		f, err := os.Open(target.Final)
		if err != nil {
			return err
		}
		verifyReporter := newProgressReporter(r.opts.Progress, "verify", "校验已有文件 "+msg.RelativePath, msg.Size, 0, baseDone, baseTotal, fileIndex, 0)
		err = hashPrefix(ctx, f, msg.Size, h, r.opts.BufferSize, verifyReporter)
		f.Close()
		if err != nil {
			return err
		}
		trailer, err := recvJSON(ctx, conn)
		if err != nil {
			return err
		}
		if trailer.Type != "file_end" {
			return errors.New("expected file_end")
		}
		actual := hex.EncodeToString(h.Sum(nil))
		if hmac.Equal([]byte(actual), []byte(trailer.SHA256)) {
			r.completed += msg.Size
			r.opts.Logger("文件已完整存在，跳过：" + target.Final)
			return sendJSON(ctx, conn, controlMessage{Type: "done", Status: "skipped", Path: target.Final})
		}
		r.opts.Logger("已有同名文件内容不同，要求发送方换名重发：" + target.Final)
		return sendJSON(ctx, conn, controlMessage{Type: "retry_unique"})
	}

	f, err := os.OpenFile(target.Part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	if err := f.Truncate(target.Offset); err != nil {
		f.Close()
		return err
	}
	if target.Offset > 0 {
		verifyReporter := newProgressReporter(r.opts.Progress, "verify", "校验已接收部分 "+msg.RelativePath, target.Offset, 0, baseDone, baseTotal, fileIndex, 0)
		if err := hashPrefix(ctx, f, target.Offset, h, r.opts.BufferSize, verifyReporter); err != nil {
			f.Close()
			return err
		}
	}
	if _, err := f.Seek(target.Offset, io.SeekStart); err != nil {
		f.Close()
		return err
	}
	reporter := newProgressReporter(r.opts.Progress, "receive", msg.RelativePath, msg.Size, target.Offset, baseDone, baseTotal, fileIndex, 0)
	buf := make([]byte, r.opts.BufferSize)
	remaining := msg.Size - target.Offset
	done := target.Offset
	reporter.update(done, true)
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			f.Close()
			return err
		}
		toRead := int64(len(buf))
		if remaining < toRead {
			toRead = remaining
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, readErr := conn.Read(buf[:toRead])
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				f.Close()
				return err
			}
			h.Write(buf[:n])
			done += int64(n)
			remaining -= int64(n)
			reporter.update(done, false)
		}
		if readErr != nil {
			if ne, ok := readErr.(net.Error); ok && ne.Timeout() && ctx.Err() == nil {
				continue
			}
			f.Close()
			return readErr
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	reporter.update(done, true)

	trailer, err := recvJSON(ctx, conn)
	if err != nil {
		return err
	}
	if trailer.Type != "file_end" {
		return errors.New("expected file_end")
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if !hmac.Equal([]byte(actual), []byte(trailer.SHA256)) {
		bad := target.Part + ".bad-" + time.Now().Format("20060102-150405")
		_ = os.Rename(target.Part, bad)
		_ = os.Remove(target.Sidecar)
		r.opts.Logger("SHA-256 不一致，坏文件已保留为：" + bad)
		return sendJSON(ctx, conn, controlMessage{Type: "error", Message: "SHA-256 mismatch"})
	}
	if err := os.Rename(target.Part, target.Final); err != nil {
		return err
	}
	_ = os.Remove(target.Sidecar)
	mtime := time.Unix(0, mtimeNs)
	_ = os.Chtimes(target.Final, mtime, mtime)
	r.completed += msg.Size
	status := "complete"
	if target.Offset > 0 {
		status = "resumed"
	}
	r.opts.Logger("完成：" + target.Final)
	return sendJSON(ctx, conn, controlMessage{
		Type: "done", Status: status, Path: target.Final, SHA256: actual,
	})
}

func testPeer(ctx context.Context, peer string, port int) (string, error) {
	conn, err := dialPeer(ctx, peer, port, 64*1024)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := sendJSON(ctx, conn, controlMessage{Type: "ping", Protocol: protocolVersion}); err != nil {
		return "", err
	}
	response, err := recvJSON(ctx, conn)
	if err != nil {
		return "", err
	}
	if response.Type != "pong" {
		return "", fmt.Errorf("unexpected response: %s", response.Type)
	}
	return response.Hostname, nil
}

type discoveredReceiver struct {
	IP       string
	Port     int
	Hostname string
}

func discoverReceivers(ctx context.Context, timeout time.Duration) ([]discoveredReceiver, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	targets := []string{"255.255.255.255", "192.168.50.255", roleIPs["A"], roleIPs["B"]}
	for _, target := range targets {
		ip := net.ParseIP(target)
		if ip == nil {
			continue
		}
		_, _ = conn.WriteToUDP([]byte(discoveryMagic), &net.UDPAddr{IP: ip, Port: discoveryPort})
	}
	found := map[string]discoveredReceiver{}
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 2048)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		n, remote, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			continue
		}
		var msg controlMessage
		if err := json.Unmarshal(buf[:n], &msg); err != nil {
			continue
		}
		if msg.App != appName {
			continue
		}
		port := msg.Port
		if port <= 0 {
			port = defaultPort
		}
		key := fmt.Sprintf("%s:%d", remote.IP.String(), port)
		found[key] = discoveredReceiver{IP: remote.IP.String(), Port: port, Hostname: msg.Hostname}
	}
	result := make([]discoveredReceiver, 0, len(found))
	for _, item := range found {
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].IP < result[j].IP })
	return result, nil
}
