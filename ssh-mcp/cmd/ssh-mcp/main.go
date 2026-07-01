package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	serverName    = "ssh-mcp"
	serverVersion = "0.1.0"
)

var sessions = newSessionManager()

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type server struct {
	mu  sync.Mutex
	enc *json.Encoder
}

type callError struct {
	Code    int
	Message string
	Data    any
}

type sshTarget struct {
	Host                 string `json:"host"`
	Port                 int    `json:"port"`
	User                 string `json:"user"`
	Password             string `json:"password"`
	PrivateKey           string `json:"privateKey"`
	PrivateKeyPath       string `json:"privateKeyPath"`
	PrivateKeyPassphrase string `json:"privateKeyPassphrase"`
	KnownHostsPolicy     string `json:"knownHostsPolicy"`
	ConnectTimeoutMs     int    `json:"connectTimeoutMs"`
}

type execArgs struct {
	sshTarget
	Command       string `json:"command"`
	Stdin         string `json:"stdin"`
	StdinEncoding string `json:"stdinEncoding"`
	AllocatePTY   bool   `json:"allocatePty"`
	Columns       int    `json:"columns"`
	Rows          int    `json:"rows"`
}

type openSessionArgs struct {
	sshTarget
	Shell          string `json:"shell"`
	Columns        int    `json:"columns"`
	Rows           int    `json:"rows"`
	MaxBufferBytes int    `json:"maxBufferBytes"`
}

type sessionIDArgs struct {
	SessionID string `json:"sessionId"`
}

type writeSessionArgs struct {
	sessionIDArgs
	Data          string `json:"data"`
	Encoding      string `json:"encoding"`
	AppendNewline bool   `json:"appendNewline"`
}

type readSessionArgs struct {
	sessionIDArgs
	MaxBytes int    `json:"maxBytes"`
	WaitMs   int    `json:"waitMs"`
	Encoding string `json:"encoding"`
}

type downloadArgs struct {
	sshTarget
	RemotePath string `json:"remotePath"`
	LocalPath  string `json:"localPath"`
	Recursive  bool   `json:"recursive"`
}

type uploadArgs struct {
	sshTarget
	RemotePath      string `json:"remotePath"`
	LocalPath       string `json:"localPath"`
	Content         string `json:"content"`
	ContentEncoding string `json:"contentEncoding"`
	FileMode        string `json:"fileMode"`
	Recursive       bool   `json:"recursive"`
}

type sessionManager struct {
	mu       sync.Mutex
	nextID   int64
	sessions map[string]*sshSession
}

type sshSession struct {
	mu             sync.Mutex
	writeMu        sync.Mutex
	closeOnce      sync.Once
	id             string
	host           string
	user           string
	command        string
	openedAt       time.Time
	client         *ssh.Client
	session        *ssh.Session
	stdin          io.WriteCloser
	done           chan struct{}
	closed         bool
	exitStatus     *int
	readError      string
	maxBufferBytes int
	bufferedBytes  int
	totalBytes     int64
	droppedBytes   int64
	chunks         []sessionChunk
}

type sessionChunk struct {
	At     time.Time
	Data   []byte
	Stream string
}

type terminalWriter struct {
	session *sshSession
	stream  string
}

func main() {
	s := &server{enc: json.NewEncoder(os.Stdout)}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			fmt.Fprintf(os.Stderr, "invalid JSON-RPC message: %v\n", err)
			continue
		}

		if len(req.ID) == 0 {
			continue
		}

		result, callErr := handleRequest(req)
		if callErr != nil {
			s.send(rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &rpcError{
					Code:    callErr.Code,
					Message: callErr.Message,
					Data:    callErr.Data,
				},
			})
			continue
		}

		s.send(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
	}

	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "stdio scanner stopped: %v\n", err)
	}

	sessions.closeAll()
}

func (s *server) send(resp rpcResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enc.Encode(resp); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write JSON-RPC response: %v\n", err)
	}
}

func handleRequest(req rpcRequest) (any, *callError) {
	switch req.Method {
	case "initialize":
		return initializeResult(req.Params), nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": tools()}, nil
	case "tools/call":
		return callTool(req.Params), nil
	case "resources/list":
		return map[string]any{"resources": []any{}}, nil
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	default:
		return nil, &callError{Code: -32601, Message: "method not found: " + req.Method}
	}
}

func initializeResult(params json.RawMessage) map[string]any {
	protocolVersion := "2024-11-05"
	var initParams struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(params) > 0 && json.Unmarshal(params, &initParams) == nil && initParams.ProtocolVersion != "" {
		protocolVersion = initParams.ProtocolVersion
	}

	return map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]string{
			"name":    serverName,
			"version": serverVersion,
		},
		"instructions": "Use ssh_* tools to execute SSH commands and keep persistent shell sessions open. Use scp_* tools for single-file and recursive directory transfer.",
	}
}

func callTool(params json.RawMessage) any {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return toolError(fmt.Errorf("invalid tools/call params: %w", err))
	}

	var (
		result any
		err    error
	)
	switch call.Name {
	case "ssh_exec":
		result, err = sshExec(call.Arguments)
	case "ssh_open_session":
		result, err = sshOpenSession(call.Arguments)
	case "ssh_write_session":
		result, err = sshWriteSession(call.Arguments)
	case "ssh_read_session":
		result, err = sshReadSession(call.Arguments)
	case "ssh_list_sessions":
		result, err = sshListSessions(call.Arguments)
	case "ssh_close_session":
		result, err = sshCloseSession(call.Arguments)
	case "scp_download":
		result, err = scpDownloadTool(call.Arguments)
	case "scp_upload":
		result, err = scpUploadTool(call.Arguments)
	default:
		err = fmt.Errorf("unknown tool %q", call.Name)
	}
	if err != nil {
		return toolError(err)
	}
	return toolJSON(result)
}

func sshExec(params json.RawMessage) (any, error) {
	var args execArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Command) == "" {
		return nil, errors.New("command is required")
	}

	client, warnings, err := dialSSH(args.sshTarget)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	defer session.Close()

	if args.AllocatePTY {
		if err := requestPTY(session, args.Columns, args.Rows); err != nil {
			return nil, err
		}
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	if strings.TrimSpace(args.Stdin) != "" {
		data, err := decodePayload(args.Stdin, args.StdinEncoding, false)
		if err != nil {
			return nil, err
		}
		session.Stdin = bytes.NewReader(data)
	}

	runErr := session.Run(args.Command)
	exitCode := 0
	if runErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitStatus()
		} else {
			return nil, runErr
		}
	}

	return map[string]any{
		"host":      args.Host,
		"port":      args.port(),
		"user":      args.User,
		"command":   args.Command,
		"exitCode":  exitCode,
		"stdout":    byteViewWithEncoding(stdout.Bytes(), "text"),
		"stderr":    byteViewWithEncoding(stderr.Bytes(), "text"),
		"warnings":  warnings,
		"succeeded": exitCode == 0,
	}, nil
}

func sshOpenSession(params json.RawMessage) (any, error) {
	var args openSessionArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	maxBufferBytes := clamp(args.MaxBufferBytes, 256*1024, 1024, 16*1024*1024)
	session, err := sessions.open(args, maxBufferBytes)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"sessionId": session.id,
		"status":    session.snapshot(),
	}, nil
}

func sshWriteSession(params json.RawMessage) (any, error) {
	var args writeSessionArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	session, err := sessions.get(args.SessionID)
	if err != nil {
		return nil, err
	}

	data, err := decodePayload(args.Data, args.Encoding, args.AppendNewline)
	if err != nil {
		return nil, err
	}

	n, err := session.write(data)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"sessionId":    session.id,
		"bytesWritten": n,
		"written":      byteView(data),
		"status":       session.snapshot(),
	}, nil
}

func sshReadSession(params json.RawMessage) (any, error) {
	var args readSessionArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	session, err := sessions.get(args.SessionID)
	if err != nil {
		return nil, err
	}

	waitMs := args.WaitMs
	if waitMs < 0 {
		return nil, errors.New("waitMs must be zero or greater")
	}
	if waitMs > 120000 {
		waitMs = 120000
	}
	maxBytes := clamp(args.MaxBytes, 64*1024, 1, 1024*1024)

	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
	for session.buffered() == 0 && waitMs > 0 && time.Now().Before(deadline) && session.active() {
		time.Sleep(25 * time.Millisecond)
	}

	data, chunks := session.drain(maxBytes)
	return map[string]any{
		"sessionId": session.id,
		"received":  byteViewWithEncoding(data, args.Encoding),
		"chunks":    sessionChunksView(chunks),
		"status":    session.snapshot(),
	}, nil
}

func sshListSessions(params json.RawMessage) (any, error) {
	var args struct{}
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}
	return map[string]any{"sessions": sessions.list()}, nil
}

func sshCloseSession(params json.RawMessage) (any, error) {
	var args sessionIDArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	session, err := sessions.remove(args.SessionID)
	if err != nil {
		return nil, err
	}

	closeErr := session.close()
	result := map[string]any{
		"sessionId": session.id,
		"closed":    true,
		"status":    session.snapshot(),
	}
	if closeErr != nil {
		result["closeWarning"] = closeErr.Error()
	}
	return result, nil
}

func scpDownloadTool(params json.RawMessage) (any, error) {
	var args downloadArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.RemotePath) == "" {
		return nil, errors.New("remotePath is required")
	}
	if strings.TrimSpace(args.LocalPath) == "" {
		return nil, errors.New("localPath is required")
	}

	client, warnings, err := dialSSH(args.sshTarget)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	localPath := filepath.Clean(args.LocalPath)
	if args.Recursive {
		files, err := downloadDirectoryAsTar(client, args.RemotePath, localPath)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"host":       args.Host,
			"remotePath": args.RemotePath,
			"localPath":  localPath,
			"recursive":  true,
			"files":      files,
			"warnings":   warnings,
		}, nil
	}

	data, mode, err := scpDownloadFile(client, args.RemotePath)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(localPath, data, mode); err != nil {
		return nil, err
	}

	return map[string]any{
		"host":         args.Host,
		"remotePath":   args.RemotePath,
		"localPath":    localPath,
		"bytesWritten": len(data),
		"fileMode":     fmt.Sprintf("%#o", mode.Perm()),
		"recursive":    false,
		"warnings":     warnings,
	}, nil
}

func scpUploadTool(params json.RawMessage) (any, error) {
	var args uploadArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.RemotePath) == "" {
		return nil, errors.New("remotePath is required")
	}

	if args.Recursive {
		if strings.TrimSpace(args.LocalPath) == "" {
			return nil, errors.New("localPath is required when recursive is true")
		}
		localPath := filepath.Clean(args.LocalPath)
		info, err := os.Stat(localPath)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New("localPath must be a directory when recursive is true")
		}

		client, warnings, err := dialSSH(args.sshTarget)
		if err != nil {
			return nil, err
		}
		defer client.Close()

		files, err := uploadDirectoryAsTar(client, localPath, args.RemotePath)
		if err != nil {
			return nil, err
		}

		return map[string]any{
			"host":       args.Host,
			"remotePath": args.RemotePath,
			"localPath":  localPath,
			"recursive":  true,
			"files":      files,
			"warnings":   warnings,
		}, nil
	}

	var data []byte
	switch {
	case strings.TrimSpace(args.LocalPath) != "":
		readData, err := os.ReadFile(filepath.Clean(args.LocalPath))
		if err != nil {
			return nil, err
		}
		data = readData
	case args.Content != "":
		decoded, err := decodePayload(args.Content, args.ContentEncoding, false)
		if err != nil {
			return nil, err
		}
		data = decoded
	default:
		return nil, errors.New("either localPath or content is required")
	}

	mode := parseFileMode(args.FileMode, 0o644)

	client, warnings, err := dialSSH(args.sshTarget)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	if err := scpUploadFile(client, args.RemotePath, data, mode); err != nil {
		return nil, err
	}

	return map[string]any{
		"host":         args.Host,
		"remotePath":   args.RemotePath,
		"bytesWritten": len(data),
		"fileMode":     fmt.Sprintf("%#o", mode.Perm()),
		"recursive":    false,
		"warnings":     warnings,
	}, nil
}

func dialSSH(target sshTarget) (*ssh.Client, []string, error) {
	if strings.TrimSpace(target.Host) == "" {
		return nil, nil, errors.New("host is required")
	}
	if strings.TrimSpace(target.User) == "" {
		return nil, nil, errors.New("user is required")
	}

	auth, warnings, err := authMethod(target)
	if err != nil {
		return nil, nil, err
	}

	config := &ssh.ClientConfig{
		User:            target.User,
		Auth:            []ssh.AuthMethod{auth},
		HostKeyCallback: hostKeyCallback(target.KnownHostsPolicy, &warnings),
		Timeout:         time.Duration(clamp(target.ConnectTimeoutMs, 10000, 100, 120000)) * time.Millisecond,
	}

	addr := fmt.Sprintf("%s:%d", target.Host, target.port())
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		return nil, warnings, err
	}
	return client, warnings, nil
}

func (t sshTarget) port() int {
	if t.Port > 0 {
		return t.Port
	}
	return 22
}

func authMethod(target sshTarget) (ssh.AuthMethod, []string, error) {
	if strings.TrimSpace(target.PrivateKey) != "" || strings.TrimSpace(target.PrivateKeyPath) != "" {
		signer, warnings, err := loadSigner(target)
		if err != nil {
			return nil, warnings, err
		}
		return ssh.PublicKeys(signer), warnings, nil
	}
	if target.Password != "" {
		return ssh.Password(target.Password), nil, nil
	}
	return nil, nil, errors.New("provide either password, privateKey, or privateKeyPath")
}

func loadSigner(target sshTarget) (ssh.Signer, []string, error) {
	var (
		keyBytes []byte
		warnings []string
		err      error
	)
	if strings.TrimSpace(target.PrivateKeyPath) != "" {
		keyPath := filepath.Clean(target.PrivateKeyPath)
		keyBytes, err = os.ReadFile(keyPath)
		if err != nil {
			return nil, warnings, err
		}
	} else {
		keyBytes = []byte(target.PrivateKey)
	}

	if target.PrivateKeyPassphrase != "" {
		signer, err := ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(target.PrivateKeyPassphrase))
		if err != nil {
			return nil, warnings, err
		}
		return signer, warnings, nil
	}

	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return nil, warnings, err
	}
	return signer, warnings, nil
}

func hostKeyCallback(policy string, warnings *[]string) ssh.HostKeyCallback {
	normalized := strings.ToLower(strings.TrimSpace(policy))
	switch normalized {
	case "", "insecure-ignore", "ignore", "accept-any":
		*warnings = append(*warnings, "host key verification is disabled")
		return ssh.InsecureIgnoreHostKey()
	default:
		*warnings = append(*warnings, "unsupported knownHostsPolicy "+policy+", falling back to insecure-ignore")
		return ssh.InsecureIgnoreHostKey()
	}
}

func requestPTY(session *ssh.Session, columns, rows int) error {
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	return session.RequestPty("xterm", clamp(rows, 24, 1, 500), clamp(columns, 80, 1, 500), modes)
}

func newSessionManager() *sessionManager {
	return &sessionManager{sessions: map[string]*sshSession{}}
}

func (m *sessionManager) open(args openSessionArgs, maxBufferBytes int) (*sshSession, error) {
	client, _, err := dialSSH(args.sshTarget)
	if err != nil {
		return nil, err
	}

	sshSessionHandle, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, err
	}

	if err := requestPTY(sshSessionHandle, args.Columns, args.Rows); err != nil {
		sshSessionHandle.Close()
		client.Close()
		return nil, err
	}

	stdin, err := sshSessionHandle.StdinPipe()
	if err != nil {
		sshSessionHandle.Close()
		client.Close()
		return nil, err
	}

	m.mu.Lock()
	m.nextID++
	id := fmt.Sprintf("ssh-%d", m.nextID)
	session := &sshSession{
		id:             id,
		host:           args.Host,
		user:           args.User,
		command:        defaultShell(args.Shell),
		openedAt:       time.Now(),
		client:         client,
		session:        sshSessionHandle,
		stdin:          stdin,
		done:           make(chan struct{}),
		maxBufferBytes: maxBufferBytes,
	}
	m.sessions[id] = session
	m.mu.Unlock()

	sshSessionHandle.Stdout = &terminalWriter{session: session, stream: "stdout"}
	sshSessionHandle.Stderr = &terminalWriter{session: session, stream: "stderr"}

	if err := sshSessionHandle.Start(defaultShell(args.Shell)); err != nil {
		m.removeOnOpenFailure(id)
		sshSessionHandle.Close()
		client.Close()
		return nil, err
	}

	go session.waitLoop()
	return session, nil
}

func (m *sessionManager) removeOnOpenFailure(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
}

func (m *sessionManager) get(id string) (*sshSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("sessionId is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("ssh session %q not found", id)
	}
	return session, nil
}

func (m *sessionManager) remove(id string) (*sshSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("sessionId is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("ssh session %q not found", id)
	}
	delete(m.sessions, id)
	return session, nil
}

func (m *sessionManager) list() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]map[string]any, 0, len(m.sessions))
	for _, session := range m.sessions {
		items = append(items, session.snapshot())
	}
	return items
}

func (m *sessionManager) closeAll() {
	m.mu.Lock()
	items := make([]*sshSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		items = append(items, session)
	}
	m.sessions = map[string]*sshSession{}
	m.mu.Unlock()

	for _, session := range items {
		_ = session.close()
	}
}

func (s *sshSession) Write(p []byte) (int, error) {
	s.addChunk("stdout", p)
	return len(p), nil
}

func (w *terminalWriter) Write(p []byte) (int, error) {
	w.session.addChunk(w.stream, p)
	return len(p), nil
}

func (s *sshSession) addChunk(stream string, data []byte) {
	copyData := append([]byte(nil), data...)
	if len(copyData) > s.maxBufferBytes {
		copyData = copyData[len(copyData)-s.maxBufferBytes:]
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.chunks = append(s.chunks, sessionChunk{At: time.Now(), Data: copyData, Stream: stream})
	s.bufferedBytes += len(copyData)
	s.totalBytes += int64(len(data))

	for s.bufferedBytes > s.maxBufferBytes && len(s.chunks) > 0 {
		excess := s.bufferedBytes - s.maxBufferBytes
		first := s.chunks[0]
		if len(first.Data) <= excess {
			s.droppedBytes += int64(len(first.Data))
			s.bufferedBytes -= len(first.Data)
			s.chunks = s.chunks[1:]
			continue
		}
		s.chunks[0].Data = first.Data[excess:]
		s.droppedBytes += int64(excess)
		s.bufferedBytes -= excess
	}
}

func (s *sshSession) waitLoop() {
	err := s.session.Wait()
	if err != nil {
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitStatus()
			s.setExitStatus(code)
		} else {
			s.setReadError(err)
		}
	} else {
		s.setExitStatus(0)
	}
	_ = s.close()
}

func (s *sshSession) setExitStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exitStatus = &code
}

func (s *sshSession) setReadError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readError = err.Error()
}

func (s *sshSession) write(data []byte) (int, error) {
	if !s.active() {
		return 0, fmt.Errorf("ssh session %q is closed", s.id)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.stdin.Write(data)
}

func (s *sshSession) drain(maxBytes int) ([]byte, []sessionChunk) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data := make([]byte, 0, min(maxBytes, s.bufferedBytes))
	chunks := make([]sessionChunk, 0)
	remaining := maxBytes

	for remaining > 0 && len(s.chunks) > 0 {
		first := s.chunks[0]
		if len(first.Data) <= remaining {
			chunkData := append([]byte(nil), first.Data...)
			data = append(data, chunkData...)
			chunks = append(chunks, sessionChunk{At: first.At, Data: chunkData, Stream: first.Stream})
			s.bufferedBytes -= len(first.Data)
			remaining -= len(first.Data)
			s.chunks = s.chunks[1:]
			continue
		}

		chunkData := append([]byte(nil), first.Data[:remaining]...)
		data = append(data, chunkData...)
		chunks = append(chunks, sessionChunk{At: first.At, Data: chunkData, Stream: first.Stream})
		s.chunks[0].Data = first.Data[remaining:]
		s.bufferedBytes -= remaining
		remaining = 0
	}

	return data, chunks
}

func (s *sshSession) buffered() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bufferedBytes
}

func (s *sshSession) active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed
}

func (s *sshSession) close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		close(s.done)
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
		if s.session != nil {
			closeErr = s.session.Close()
		}
		if s.client != nil {
			_ = s.client.Close()
		}
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
	})
	return closeErr
}

func (s *sshSession) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := map[string]any{
		"sessionId":      s.id,
		"host":           s.host,
		"user":           s.user,
		"command":        s.command,
		"openedAt":       s.openedAt.Format(time.RFC3339Nano),
		"closed":         s.closed,
		"bufferedBytes":  s.bufferedBytes,
		"totalBytes":     s.totalBytes,
		"droppedBytes":   s.droppedBytes,
		"maxBufferBytes": s.maxBufferBytes,
	}
	if s.exitStatus != nil {
		result["exitStatus"] = *s.exitStatus
	}
	if s.readError != "" {
		result["readError"] = s.readError
	}
	return result
}

func scpDownloadFile(client *ssh.Client, remotePath string) ([]byte, os.FileMode, error) {
	session, err := client.NewSession()
	if err != nil {
		return nil, 0, err
	}
	defer session.Close()

	stdout, err := session.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		return nil, 0, err
	}
	session.Stderr = os.Stderr

	if err := session.Start("scp -f " + shellQuote(remotePath)); err != nil {
		return nil, 0, err
	}

	reader := bufio.NewReader(stdout)
	if _, err := stdin.Write([]byte{0}); err != nil {
		return nil, 0, err
	}

	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, 0, err
	}
	if len(header) == 0 || header[0] != 'C' {
		return nil, 0, fmt.Errorf("unexpected scp header: %q", strings.TrimSpace(header))
	}

	parts := strings.SplitN(strings.TrimSpace(header[1:]), " ", 3)
	if len(parts) != 3 {
		return nil, 0, fmt.Errorf("invalid scp header: %q", strings.TrimSpace(header))
	}

	modeValue, err := strconv.ParseUint(parts[0], 8, 32)
	if err != nil {
		return nil, 0, err
	}
	size, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, 0, err
	}

	if _, err := stdin.Write([]byte{0}); err != nil {
		return nil, 0, err
	}

	data := make([]byte, size)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, 0, err
	}

	if _, err := reader.ReadByte(); err != nil {
		return nil, 0, err
	}
	if _, err := stdin.Write([]byte{0}); err != nil {
		return nil, 0, err
	}

	if err := session.Wait(); err != nil {
		return nil, 0, err
	}
	return data, os.FileMode(modeValue), nil
}

func scpUploadFile(client *ssh.Client, remotePath string, data []byte, mode os.FileMode) error {
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	stdin, err := session.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		return err
	}
	session.Stderr = os.Stderr

	if err := session.Start("scp -t " + shellQuote(remotePath)); err != nil {
		return err
	}

	reader := bufio.NewReader(stdout)
	if err := expectSCPAck(reader); err != nil {
		return err
	}

	base := filepath.Base(remotePath)
	header := fmt.Sprintf("C%04o %d %s\n", mode.Perm(), len(data), base)
	if _, err := io.WriteString(stdin, header); err != nil {
		return err
	}
	if err := expectSCPAck(reader); err != nil {
		return err
	}

	if _, err := stdin.Write(data); err != nil {
		return err
	}
	if _, err := stdin.Write([]byte{0}); err != nil {
		return err
	}
	if err := expectSCPAck(reader); err != nil {
		return err
	}
	if err := stdin.Close(); err != nil {
		return err
	}
	return session.Wait()
}

func downloadDirectoryAsTar(client *ssh.Client, remotePath, localRoot string) (int, error) {
	session, err := client.NewSession()
	if err != nil {
		return 0, err
	}
	defer session.Close()

	parent := filepath.ToSlash(filepath.Dir(remotePath))
	base := filepath.Base(remotePath)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return 0, errors.New("remotePath must point to a directory name when recursive is true")
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		return 0, err
	}
	var stderr bytes.Buffer
	session.Stderr = &stderr

	command := "tar -C " + shellQuote(parent) + " -cf - " + shellQuote(base)
	if err := session.Start(command); err != nil {
		return 0, err
	}

	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return 0, err
	}

	count, extractErr := extractTarStream(stdout, localRoot)
	waitErr := session.Wait()
	if extractErr != nil {
		return count, extractErr
	}
	if waitErr != nil {
		if stderr.Len() > 0 {
			return count, fmt.Errorf("%w: %s", waitErr, strings.TrimSpace(stderr.String()))
		}
		return count, waitErr
	}
	return count, nil
}

func uploadDirectoryAsTar(client *ssh.Client, localPath, remoteRoot string) (int, error) {
	session, err := client.NewSession()
	if err != nil {
		return 0, err
	}
	defer session.Close()

	stdin, err := session.StdinPipe()
	if err != nil {
		return 0, err
	}
	var stderr bytes.Buffer
	session.Stderr = &stderr

	command := "mkdir -p " + shellQuote(remoteRoot) + " && tar -C " + shellQuote(remoteRoot) + " -xf -"
	if err := session.Start(command); err != nil {
		return 0, err
	}

	countCh := make(chan int, 1)
	errCh := make(chan error, 1)
	go func() {
		defer stdin.Close()
		count, writeErr := writeTarStream(stdin, localPath)
		if writeErr != nil {
			errCh <- writeErr
			return
		}
		countCh <- count
	}()

	waitErr := session.Wait()
	select {
	case writeErr := <-errCh:
		return 0, writeErr
	default:
	}
	count := 0
	select {
	case count = <-countCh:
	default:
	}
	if waitErr != nil {
		if stderr.Len() > 0 {
			return count, fmt.Errorf("%w: %s", waitErr, strings.TrimSpace(stderr.String()))
		}
		return count, waitErr
	}
	return count, nil
}

func extractTarStream(r io.Reader, destRoot string) (int, error) {
	tr := tar.NewReader(r)
	files := 0
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return files, err
		}

		targetPath, err := safeJoin(destRoot, header.Name)
		if err != nil {
			return files, err
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, os.FileMode(header.Mode)); err != nil {
				return files, err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return files, err
			}
			file, err := os.OpenFile(targetPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(header.Mode))
			if err != nil {
				return files, err
			}
			if _, err := io.Copy(file, tr); err != nil {
				file.Close()
				return files, err
			}
			if err := file.Close(); err != nil {
				return files, err
			}
			files++
		}
	}
}

func writeTarStream(w io.Writer, sourceRoot string) (int, error) {
	tw := tar.NewWriter(w)
	defer tw.Close()

	parent := filepath.Dir(sourceRoot)
	base := filepath.Base(sourceRoot)
	files := 0

	err := filepath.Walk(sourceRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(parent, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if path == sourceRoot {
			name = base
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = name
		if info.IsDir() && !strings.HasSuffix(header.Name, "/") {
			header.Name += "/"
		}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			if _, err := io.Copy(tw, file); err != nil {
				file.Close()
				return err
			}
			if err := file.Close(); err != nil {
				return err
			}
			files++
		}
		return nil
	})
	return files, err
}

func safeJoin(root, name string) (string, error) {
	cleanName := filepath.Clean(filepath.FromSlash(name))
	if cleanName == "." {
		return root, nil
	}
	if strings.HasPrefix(cleanName, "..") || filepath.IsAbs(cleanName) {
		return "", fmt.Errorf("tar entry escapes destination: %s", name)
	}
	target := filepath.Join(root, cleanName)
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("tar entry escapes destination: %s", name)
	}
	return target, nil
}

func expectSCPAck(reader *bufio.Reader) error {
	code, err := reader.ReadByte()
	if err != nil {
		return err
	}
	switch code {
	case 0:
		return nil
	case 1, 2:
		msg, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		return fmt.Errorf("scp error: %s", strings.TrimSpace(msg))
	default:
		return fmt.Errorf("unexpected scp ack byte: %d", code)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func parseFileMode(value string, def os.FileMode) os.FileMode {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return def
	}
	n, err := strconv.ParseUint(trimmed, 8, 32)
	if err != nil {
		return def
	}
	return os.FileMode(n)
}

func defaultShell(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "sh"
	}
	return trimmed
}

func decodeArgs(params json.RawMessage, target any) error {
	if len(params) == 0 || string(params) == "null" {
		params = []byte("{}")
	}
	if err := json.Unmarshal(params, target); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func decodePayload(value, encoding string, appendNewline bool) ([]byte, error) {
	enc := strings.ToLower(strings.TrimSpace(encoding))
	if enc == "" {
		enc = "text"
	}

	var data []byte
	switch enc {
	case "text", "utf8", "utf-8":
		data = []byte(value)
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		data = decoded
	default:
		return nil, fmt.Errorf("unsupported encoding %q; use text or base64", encoding)
	}

	if appendNewline {
		data = append(data, '\n')
	}
	return data, nil
}

func toolJSON(v any) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolError(err)
	}
	return toolText(string(b), false)
}

func toolError(err error) map[string]any {
	return toolText(err.Error(), true)
}

func toolText(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]string{
			{"type": "text", "text": text},
		},
		"isError": isError,
	}
}

func byteView(data []byte) map[string]any {
	return byteViewWithEncoding(data, "")
}

func byteViewWithEncoding(data []byte, encoding string) map[string]any {
	view := map[string]any{
		"bytes":  len(data),
		"text":   textPreview(data),
		"base64": base64.StdEncoding.EncodeToString(data),
	}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "text", "utf8", "utf-8":
		view["data"] = view["text"]
		view["encoding"] = "text"
	case "base64":
		view["data"] = view["base64"]
		view["encoding"] = "base64"
	}
	return view
}

func textPreview(data []byte) string {
	const maxPreview = 4000
	s := strings.ToValidUTF8(string(data), ".")
	if len(s) > maxPreview {
		return s[:maxPreview] + "..."
	}
	return s
}

type monitorChunk struct {
	At     string `json:"at"`
	Stream string `json:"stream"`
	Bytes  int    `json:"bytes"`
	Text   string `json:"text"`
}

func sessionChunksView(chunks []sessionChunk) []monitorChunk {
	out := make([]monitorChunk, 0, len(chunks))
	for _, chunk := range chunks {
		out = append(out, monitorChunk{
			At:     chunk.At.Format(time.RFC3339Nano),
			Stream: chunk.Stream,
			Bytes:  len(chunk.Data),
			Text:   textPreview(chunk.Data),
		})
	}
	return out
}

func clamp(value, def, minValue, maxValue int) int {
	if value == 0 {
		value = def
	}
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func tools() []map[string]any {
	return []map[string]any{
		{
			"name":        "ssh_exec",
			"description": "Open an SSH connection, run one command, collect stdout and stderr, then close it.",
			"inputSchema": sshSchema([]string{"host", "user", "command"}, map[string]any{
				"command":       map[string]any{"type": "string", "description": "Shell command to execute remotely."},
				"stdin":         map[string]any{"type": "string", "description": "Optional stdin payload to feed into the command."},
				"stdinEncoding": map[string]any{"type": "string", "enum": []string{"text", "base64"}, "default": "text"},
				"allocatePty":   map[string]any{"type": "boolean", "default": false},
				"columns":       map[string]any{"type": "integer", "default": 80, "minimum": 1, "maximum": 500},
				"rows":          map[string]any{"type": "integer", "default": 24, "minimum": 1, "maximum": 500},
			}),
		},
		{
			"name":        "ssh_open_session",
			"description": "Open a persistent interactive shell session with background output buffering.",
			"inputSchema": sshSchema([]string{"host", "user"}, map[string]any{
				"shell":          map[string]any{"type": "string", "default": "sh", "description": "Program to start remotely, for example sh or bash."},
				"columns":        map[string]any{"type": "integer", "default": 80, "minimum": 1, "maximum": 500},
				"rows":           map[string]any{"type": "integer", "default": 24, "minimum": 1, "maximum": 500},
				"maxBufferBytes": map[string]any{"type": "integer", "default": 262144, "minimum": 1024, "maximum": 16777216},
			}),
		},
		{
			"name":        "ssh_write_session",
			"description": "Write text or base64 bytes to an already-open persistent SSH session.",
			"inputSchema": sessionSchema([]string{"sessionId", "data"}, map[string]any{
				"data":          map[string]any{"type": "string", "description": "Payload to write into the remote shell."},
				"encoding":      map[string]any{"type": "string", "enum": []string{"text", "base64"}, "default": "text"},
				"appendNewline": map[string]any{"type": "boolean", "default": true},
			}),
		},
		{
			"name":        "ssh_read_session",
			"description": "Read and clear buffered output from a persistent SSH session. Optionally wait for new output.",
			"inputSchema": sessionSchema([]string{"sessionId"}, map[string]any{
				"maxBytes": map[string]any{"type": "integer", "default": 65536, "minimum": 1, "maximum": 1048576},
				"waitMs":   map[string]any{"type": "integer", "default": 0, "minimum": 0, "maximum": 120000},
				"encoding": map[string]any{"type": "string", "enum": []string{"text", "base64"}, "description": "Optional preferred data field in the response."},
			}),
		},
		{
			"name":        "ssh_list_sessions",
			"description": "List persistent SSH sessions held by this MCP server process.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "ssh_close_session",
			"description": "Close a persistent SSH session and release the connection.",
			"inputSchema": sessionSchema([]string{"sessionId"}, map[string]any{}),
		},
		{
			"name":        "scp_download",
			"description": "Download one remote file, or recursively download one remote directory, to a local path inside the workspace.",
			"inputSchema": sshSchema([]string{"host", "user", "remotePath", "localPath"}, map[string]any{
				"remotePath": map[string]any{"type": "string", "description": "Remote file path to fetch."},
				"localPath":  map[string]any{"type": "string", "description": "Local destination path on this machine. For recursive copies this is the destination directory root."},
				"recursive":  map[string]any{"type": "boolean", "default": false},
			}),
		},
		{
			"name":        "scp_upload",
			"description": "Upload one local file or inline content, or recursively upload one local directory, to a remote path.",
			"inputSchema": sshSchema([]string{"host", "user", "remotePath"}, map[string]any{
				"remotePath":      map[string]any{"type": "string", "description": "Remote destination file path. For recursive copies this is the destination directory root."},
				"localPath":       map[string]any{"type": "string", "description": "Optional local source file path, or a local source directory when recursive is true."},
				"content":         map[string]any{"type": "string", "description": "Optional inline content to upload instead of localPath."},
				"contentEncoding": map[string]any{"type": "string", "enum": []string{"text", "base64"}, "default": "text"},
				"fileMode":        map[string]any{"type": "string", "default": "0644", "description": "Octal POSIX mode string for the uploaded file."},
				"recursive":       map[string]any{"type": "boolean", "default": false},
			}),
		},
	}
}

func sshSchema(required []string, extra map[string]any) map[string]any {
	properties := sshProperties()
	for key, value := range extra {
		properties[key] = value
	}
	return map[string]any{
		"type":       "object",
		"required":   required,
		"properties": properties,
	}
}

func sessionSchema(required []string, extra map[string]any) map[string]any {
	properties := map[string]any{
		"sessionId": map[string]any{"type": "string", "description": "Session ID returned by ssh_open_session."},
	}
	for key, value := range extra {
		properties[key] = value
	}
	return map[string]any{
		"type":       "object",
		"required":   required,
		"properties": properties,
	}
}

func sshProperties() map[string]any {
	return map[string]any{
		"host":                 map[string]any{"type": "string", "description": "Hostname or IP address of the SSH server."},
		"port":                 map[string]any{"type": "integer", "default": 22, "minimum": 1, "maximum": 65535},
		"user":                 map[string]any{"type": "string", "description": "SSH username."},
		"password":             map[string]any{"type": "string", "description": "Optional password authentication secret."},
		"privateKey":           map[string]any{"type": "string", "description": "Optional PEM private key content."},
		"privateKeyPath":       map[string]any{"type": "string", "description": "Optional private key file path on this machine."},
		"privateKeyPassphrase": map[string]any{"type": "string", "description": "Optional passphrase for an encrypted private key."},
		"knownHostsPolicy":     map[string]any{"type": "string", "enum": []string{"insecure-ignore"}, "default": "insecure-ignore"},
		"connectTimeoutMs":     map[string]any{"type": "integer", "default": 10000, "minimum": 100, "maximum": 120000},
	}
}
