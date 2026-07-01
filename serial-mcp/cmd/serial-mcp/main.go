package main

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.bug.st/serial"
	"go.bug.st/serial/enumerator"
)

const (
	serverName    = "serial-mcp"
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

type callError struct {
	Code    int
	Message string
	Data    any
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
		"instructions": "Use serial_* tools to list ports, read, write, exchange frames, monitor output, debug serial control lines, and keep persistent serial sessions open.",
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
	case "serial_list_ports":
		result, err = serialListPorts(call.Arguments)
	case "serial_write":
		result, err = serialWrite(call.Arguments)
	case "serial_read":
		result, err = serialRead(call.Arguments)
	case "serial_exchange":
		result, err = serialExchange(call.Arguments)
	case "serial_monitor":
		result, err = serialMonitor(call.Arguments)
	case "serial_signals":
		result, err = serialSignals(call.Arguments)
	case "serial_open_session":
		result, err = serialOpenSession(call.Arguments)
	case "serial_write_session":
		result, err = serialWriteSession(call.Arguments)
	case "serial_read_session":
		result, err = serialReadSession(call.Arguments)
	case "serial_list_sessions":
		result, err = serialListSessions(call.Arguments)
	case "serial_close_session":
		result, err = serialCloseSession(call.Arguments)
	default:
		err = fmt.Errorf("unknown tool %q", call.Name)
	}
	if err != nil {
		return toolError(err)
	}
	return toolJSON(result)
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

type portConfig struct {
	Port          string `json:"port"`
	BaudRate      int    `json:"baudRate"`
	Baud          int    `json:"baud"`
	DataBits      int    `json:"dataBits"`
	Parity        string `json:"parity"`
	StopBits      string `json:"stopBits"`
	ReadTimeoutMs int    `json:"readTimeoutMs"`
	RTS           *bool  `json:"rts"`
	DTR           *bool  `json:"dtr"`
}

func (c portConfig) baudRate() int {
	if c.BaudRate > 0 {
		return c.BaudRate
	}
	if c.Baud > 0 {
		return c.Baud
	}
	return 115200
}

func (c portConfig) dataBits() int {
	if c.DataBits == 0 {
		return 8
	}
	return c.DataBits
}

func (c portConfig) readTimeout() time.Duration {
	ms := clamp(c.ReadTimeoutMs, 100, 10, 5000)
	return time.Duration(ms) * time.Millisecond
}

func openSerial(c portConfig) (serial.Port, []string, error) {
	if strings.TrimSpace(c.Port) == "" {
		return nil, nil, errors.New("port is required, for example COM3 or /dev/ttyUSB0")
	}

	parity, err := parseParity(c.Parity)
	if err != nil {
		return nil, nil, err
	}
	stopBits, err := parseStopBits(c.StopBits)
	if err != nil {
		return nil, nil, err
	}
	dataBits := c.dataBits()
	if dataBits < 5 || dataBits > 8 {
		return nil, nil, fmt.Errorf("dataBits must be between 5 and 8, got %d", dataBits)
	}

	mode := &serial.Mode{
		BaudRate: c.baudRate(),
		DataBits: dataBits,
		Parity:   parity,
		StopBits: stopBits,
	}
	port, err := serial.Open(c.Port, mode)
	if err != nil {
		return nil, nil, err
	}

	var warnings []string
	if err := port.SetReadTimeout(c.readTimeout()); err != nil {
		warnings = append(warnings, "set read timeout: "+err.Error())
	}
	if c.RTS != nil {
		if err := port.SetRTS(*c.RTS); err != nil {
			warnings = append(warnings, "set RTS: "+err.Error())
		}
	}
	if c.DTR != nil {
		if err := port.SetDTR(*c.DTR); err != nil {
			warnings = append(warnings, "set DTR: "+err.Error())
		}
	}

	return port, warnings, nil
}

func parseParity(value string) (serial.Parity, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "none", "no", "n":
		return serial.NoParity, nil
	case "odd", "o":
		return serial.OddParity, nil
	case "even", "e":
		return serial.EvenParity, nil
	case "mark", "m":
		return serial.MarkParity, nil
	case "space", "s":
		return serial.SpaceParity, nil
	default:
		return serial.NoParity, fmt.Errorf("unsupported parity %q; use none, odd, even, mark, or space", value)
	}
}

func parseStopBits(value string) (serial.StopBits, error) {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), "-", ""))
	switch normalized {
	case "", "1", "one":
		return serial.OneStopBit, nil
	case "1.5", "onepointfive", "oneandahalf":
		return serial.OnePointFiveStopBits, nil
	case "2", "two":
		return serial.TwoStopBits, nil
	default:
		return serial.OneStopBit, fmt.Errorf("unsupported stopBits %q; use one, 1.5, or two", value)
	}
}

type listPortsArgs struct {
	IncludeDetails bool `json:"includeDetails"`
}

func serialListPorts(params json.RawMessage) (any, error) {
	var args listPortsArgs
	_ = json.Unmarshal(params, &args)

	ports, err := enumerator.GetDetailedPortsList()
	if err != nil {
		return nil, err
	}

	items := make([]map[string]any, 0, len(ports))
	for _, p := range ports {
		item := map[string]any{
			"name": p.Name,
		}
		if args.IncludeDetails {
			item["isUSB"] = p.IsUSB
			item["vid"] = p.VID
			item["pid"] = p.PID
			item["serialNumber"] = p.SerialNumber
			item["product"] = p.Product
		}
		items = append(items, item)
	}

	return map[string]any{
		"ports": items,
		"count": len(items),
	}, nil
}

type writeArgs struct {
	portConfig
	Data          string `json:"data"`
	Encoding      string `json:"encoding"`
	AppendNewline bool   `json:"appendNewline"`
	Drain         *bool  `json:"drain"`
}

func serialWrite(params json.RawMessage) (any, error) {
	var args writeArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}
	data, err := decodePayload(args.Data, args.Encoding, args.AppendNewline)
	if err != nil {
		return nil, err
	}

	port, warnings, err := openSerial(args.portConfig)
	if err != nil {
		return nil, err
	}
	defer port.Close()

	n, err := port.Write(data)
	if err != nil {
		return nil, err
	}
	if args.Drain == nil || *args.Drain {
		if err := port.Drain(); err != nil {
			warnings = append(warnings, "drain: "+err.Error())
		}
	}

	return map[string]any{
		"port":         args.Port,
		"baudRate":     args.baudRate(),
		"bytesWritten": n,
		"requested":    byteView(data),
		"warnings":     warnings,
	}, nil
}

type readArgs struct {
	portConfig
	DurationMs int    `json:"durationMs"`
	MaxBytes   int    `json:"maxBytes"`
	Encoding   string `json:"encoding"`
}

func serialRead(params json.RawMessage) (any, error) {
	var args readArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	port, warnings, err := openSerial(args.portConfig)
	if err != nil {
		return nil, err
	}
	defer port.Close()

	durationMs := clamp(args.DurationMs, 1000, 1, 120000)
	maxBytes := clamp(args.MaxBytes, 4096, 1, 1024*1024)
	data, err := readBytes(port, time.Duration(durationMs)*time.Millisecond, maxBytes)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"port":       args.Port,
		"baudRate":   args.baudRate(),
		"durationMs": durationMs,
		"received":   byteViewWithEncoding(data, args.Encoding),
		"warnings":   warnings,
	}, nil
}

type exchangeArgs struct {
	portConfig
	Data              string `json:"data"`
	WriteEncoding     string `json:"writeEncoding"`
	ReadEncoding      string `json:"readEncoding"`
	AppendNewline     bool   `json:"appendNewline"`
	DelayAfterWriteMs int    `json:"delayAfterWriteMs"`
	ReadDurationMs    int    `json:"readDurationMs"`
	MaxBytes          int    `json:"maxBytes"`
	Drain             *bool  `json:"drain"`
}

func serialExchange(params json.RawMessage) (any, error) {
	var args exchangeArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}
	data, err := decodePayload(args.Data, args.WriteEncoding, args.AppendNewline)
	if err != nil {
		return nil, err
	}

	port, warnings, err := openSerial(args.portConfig)
	if err != nil {
		return nil, err
	}
	defer port.Close()

	n, err := port.Write(data)
	if err != nil {
		return nil, err
	}
	if args.Drain == nil || *args.Drain {
		if err := port.Drain(); err != nil {
			warnings = append(warnings, "drain: "+err.Error())
		}
	}

	delayMs := clamp(args.DelayAfterWriteMs, 20, 0, 60000)
	if delayMs > 0 {
		time.Sleep(time.Duration(delayMs) * time.Millisecond)
	}

	readDurationMs := clamp(args.ReadDurationMs, 1000, 1, 120000)
	maxBytes := clamp(args.MaxBytes, 4096, 1, 1024*1024)
	reply, err := readBytes(port, time.Duration(readDurationMs)*time.Millisecond, maxBytes)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"port":              args.Port,
		"baudRate":          args.baudRate(),
		"bytesWritten":      n,
		"delayAfterWriteMs": delayMs,
		"readDurationMs":    readDurationMs,
		"written":           byteView(data),
		"received":          byteViewWithEncoding(reply, args.ReadEncoding),
		"warnings":          warnings,
	}, nil
}

type monitorArgs struct {
	portConfig
	DurationMs int `json:"durationMs"`
	MaxBytes   int `json:"maxBytes"`
	ChunkBytes int `json:"chunkBytes"`
}

func serialMonitor(params json.RawMessage) (any, error) {
	var args monitorArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	port, warnings, err := openSerial(args.portConfig)
	if err != nil {
		return nil, err
	}
	defer port.Close()

	durationMs := clamp(args.DurationMs, 5000, 1, 120000)
	maxBytes := clamp(args.MaxBytes, 65536, 1, 1024*1024)
	chunkBytes := clamp(args.ChunkBytes, 256, 1, 4096)
	chunks, total, err := readChunks(port, time.Duration(durationMs)*time.Millisecond, maxBytes, chunkBytes)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"port":       args.Port,
		"baudRate":   args.baudRate(),
		"durationMs": durationMs,
		"bytesRead":  total,
		"chunks":     chunks,
		"warnings":   warnings,
	}, nil
}

type signalsArgs struct {
	portConfig
	BreakMs int `json:"breakMs"`
}

func serialSignals(params json.RawMessage) (any, error) {
	var args signalsArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	port, warnings, err := openSerial(args.portConfig)
	if err != nil {
		return nil, err
	}
	defer port.Close()

	if args.BreakMs > 0 {
		if err := port.Break(time.Duration(clamp(args.BreakMs, 100, 1, 10000)) * time.Millisecond); err != nil {
			warnings = append(warnings, "break: "+err.Error())
		}
	}

	status, err := port.GetModemStatusBits()
	result := map[string]any{
		"port":     args.Port,
		"baudRate": args.baudRate(),
		"warnings": warnings,
	}
	if err != nil {
		result["statusError"] = err.Error()
	} else {
		result["status"] = map[string]bool{
			"cts": status.CTS,
			"dsr": status.DSR,
			"ri":  status.RI,
			"dcd": status.DCD,
		}
	}
	return result, nil
}

type sessionManager struct {
	mu       sync.Mutex
	nextID   int64
	sessions map[string]*serialSession
}

type serialSession struct {
	mu             sync.Mutex
	writeMu        sync.Mutex
	closeOnce      sync.Once
	id             string
	portName       string
	baudRate       int
	openedAt       time.Time
	warnings       []string
	port           serial.Port
	done           chan struct{}
	closed         bool
	readError      string
	maxBufferBytes int
	bufferedBytes  int
	totalBytes     int64
	droppedBytes   int64
	chunks         []sessionChunk
}

type sessionChunk struct {
	At   time.Time
	Data []byte
}

type openSessionArgs struct {
	portConfig
	MaxBufferBytes int `json:"maxBufferBytes"`
}

type sessionIDArgs struct {
	SessionID string `json:"sessionId"`
}

type writeSessionArgs struct {
	sessionIDArgs
	Data          string `json:"data"`
	Encoding      string `json:"encoding"`
	AppendNewline bool   `json:"appendNewline"`
	Drain         *bool  `json:"drain"`
}

type readSessionArgs struct {
	sessionIDArgs
	MaxBytes int    `json:"maxBytes"`
	WaitMs   int    `json:"waitMs"`
	Encoding string `json:"encoding"`
}

func newSessionManager() *sessionManager {
	return &sessionManager{sessions: map[string]*serialSession{}}
}

func serialOpenSession(params json.RawMessage) (any, error) {
	var args openSessionArgs
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}

	maxBufferBytes := clamp(args.MaxBufferBytes, 256*1024, 1024, 16*1024*1024)
	session, err := sessions.open(args.portConfig, maxBufferBytes)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"sessionId": session.id,
		"status":    session.snapshot(),
	}, nil
}

func serialWriteSession(params json.RawMessage) (any, error) {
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

	n, warnings, err := session.write(data, args.Drain == nil || *args.Drain)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"sessionId":     session.id,
		"port":          session.portName,
		"baudRate":      session.baudRate,
		"bytesWritten":  n,
		"written":       byteView(data),
		"writeWarnings": warnings,
		"status":        session.snapshot(),
	}, nil
}

func serialReadSession(params json.RawMessage) (any, error) {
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
		"port":      session.portName,
		"baudRate":  session.baudRate,
		"received":  byteViewWithEncoding(data, args.Encoding),
		"chunks":    sessionChunksView(chunks),
		"status":    session.snapshot(),
	}, nil
}

func serialListSessions(params json.RawMessage) (any, error) {
	var args struct{}
	if err := decodeArgs(params, &args); err != nil {
		return nil, err
	}
	return map[string]any{"sessions": sessions.list()}, nil
}

func serialCloseSession(params json.RawMessage) (any, error) {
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

func (m *sessionManager) open(config portConfig, maxBufferBytes int) (*serialSession, error) {
	port, warnings, err := openSerial(config)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.nextID++
	id := fmt.Sprintf("serial-%d", m.nextID)
	session := &serialSession{
		id:             id,
		portName:       config.Port,
		baudRate:       config.baudRate(),
		openedAt:       time.Now(),
		warnings:       warnings,
		port:           port,
		done:           make(chan struct{}),
		maxBufferBytes: maxBufferBytes,
	}
	m.sessions[id] = session
	m.mu.Unlock()

	go session.readLoop()
	return session, nil
}

func (m *sessionManager) get(id string) (*serialSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("sessionId is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("serial session %q not found", id)
	}
	return session, nil
}

func (m *sessionManager) remove(id string) (*serialSession, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("sessionId is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("serial session %q not found", id)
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
	items := make([]*serialSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		items = append(items, session)
	}
	m.sessions = map[string]*serialSession{}
	m.mu.Unlock()

	for _, session := range items {
		_ = session.close()
	}
}

func (s *serialSession) readLoop() {
	buf := make([]byte, 512)
	for {
		select {
		case <-s.done:
			return
		default:
		}

		n, err := s.port.Read(buf)
		if n > 0 {
			s.addChunk(buf[:n])
		}
		if err != nil && !errors.Is(err, io.EOF) {
			select {
			case <-s.done:
				return
			default:
			}
			s.setReadError(err)
			_ = s.close()
			return
		}
	}
}

func (s *serialSession) addChunk(data []byte) {
	copyData := append([]byte(nil), data...)
	if len(copyData) > s.maxBufferBytes {
		copyData = copyData[len(copyData)-s.maxBufferBytes:]
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.chunks = append(s.chunks, sessionChunk{At: time.Now(), Data: copyData})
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

func (s *serialSession) setReadError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readError = err.Error()
}

func (s *serialSession) write(data []byte, drain bool) (int, []string, error) {
	if !s.active() {
		return 0, nil, fmt.Errorf("serial session %q is closed", s.id)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	n, err := s.port.Write(data)
	if err != nil {
		return n, nil, err
	}

	var warnings []string
	if drain {
		if err := s.port.Drain(); err != nil {
			warnings = append(warnings, "drain: "+err.Error())
		}
	}
	return n, warnings, nil
}

func (s *serialSession) drain(maxBytes int) ([]byte, []sessionChunk) {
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
			chunks = append(chunks, sessionChunk{At: first.At, Data: chunkData})
			s.bufferedBytes -= len(first.Data)
			remaining -= len(first.Data)
			s.chunks = s.chunks[1:]
			continue
		}

		chunkData := append([]byte(nil), first.Data[:remaining]...)
		data = append(data, chunkData...)
		chunks = append(chunks, sessionChunk{At: first.At, Data: chunkData})
		s.chunks[0].Data = first.Data[remaining:]
		s.bufferedBytes -= remaining
		remaining = 0
	}

	return data, chunks
}

func (s *serialSession) buffered() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bufferedBytes
}

func (s *serialSession) active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.readError == ""
}

func (s *serialSession) close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		err = s.port.Close()
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
	})
	return err
}

func (s *serialSession) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := map[string]any{
		"sessionId":      s.id,
		"port":           s.portName,
		"baudRate":       s.baudRate,
		"openedAt":       s.openedAt.Format(time.RFC3339Nano),
		"closed":         s.closed,
		"bufferedBytes":  s.bufferedBytes,
		"totalBytes":     s.totalBytes,
		"droppedBytes":   s.droppedBytes,
		"maxBufferBytes": s.maxBufferBytes,
		"warnings":       s.warnings,
	}
	if s.readError != "" {
		result["readError"] = s.readError
	}
	return result
}

func sessionChunksView(chunks []sessionChunk) []monitorChunk {
	out := make([]monitorChunk, 0, len(chunks))
	for _, chunk := range chunks {
		out = append(out, monitorChunk{
			At:    chunk.At.Format(time.RFC3339Nano),
			Bytes: len(chunk.Data),
			Hex:   hexDump(chunk.Data),
			Text:  textPreview(chunk.Data),
		})
	}
	return out
}

type monitorChunk struct {
	At    string `json:"at"`
	Bytes int    `json:"bytes"`
	Hex   string `json:"hex"`
	Text  string `json:"text"`
}

func readChunks(port serial.Port, duration time.Duration, maxBytes, chunkBytes int) ([]monitorChunk, int, error) {
	deadline := time.Now().Add(duration)
	buf := make([]byte, chunkBytes)
	var chunks []monitorChunk
	total := 0

	for total < maxBytes && time.Now().Before(deadline) {
		limit := min(chunkBytes, maxBytes-total)
		n, err := port.Read(buf[:limit])
		if n > 0 {
			data := append([]byte(nil), buf[:n]...)
			total += n
			chunks = append(chunks, monitorChunk{
				At:    time.Now().Format(time.RFC3339Nano),
				Bytes: n,
				Hex:   hexDump(data),
				Text:  textPreview(data),
			})
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return chunks, total, err
		}
	}
	return chunks, total, nil
}

func readBytes(port serial.Port, duration time.Duration, maxBytes int) ([]byte, error) {
	deadline := time.Now().Add(duration)
	buf := make([]byte, min(512, maxBytes))
	out := make([]byte, 0, min(512, maxBytes))

	for len(out) < maxBytes && time.Now().Before(deadline) {
		limit := min(len(buf), maxBytes-len(out))
		n, err := port.Read(buf[:limit])
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return out, err
		}
	}
	return out, nil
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
	case "hex":
		cleaned := cleanHex(value)
		if len(cleaned)%2 != 0 {
			return nil, errors.New("hex payload must contain an even number of digits")
		}
		decoded, err := hex.DecodeString(cleaned)
		if err != nil {
			return nil, err
		}
		data = decoded
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
		if err != nil {
			return nil, err
		}
		data = decoded
	default:
		return nil, fmt.Errorf("unsupported encoding %q; use text, hex, or base64", encoding)
	}

	if appendNewline {
		data = append(data, '\n')
	}
	return data, nil
}

func cleanHex(value string) string {
	value = strings.ReplaceAll(value, "0x", "")
	value = strings.ReplaceAll(value, "0X", "")
	var b strings.Builder
	for _, r := range value {
		if unicode.IsSpace(r) || strings.ContainsRune(",:-_", r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func byteView(data []byte) map[string]any {
	return byteViewWithEncoding(data, "")
}

func byteViewWithEncoding(data []byte, encoding string) map[string]any {
	view := map[string]any{
		"bytes":  len(data),
		"hex":    hexDump(data),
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
	case "hex":
		view["data"] = view["hex"]
		view["encoding"] = "hex"
	}
	return view
}

func hexDump(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	raw := strings.ToUpper(hex.EncodeToString(data))
	parts := make([]string, 0, len(raw)/2)
	for i := 0; i < len(raw); i += 2 {
		parts = append(parts, raw[i:i+2])
	}
	return strings.Join(parts, " ")
}

func textPreview(data []byte) string {
	const maxPreview = 1000
	s := strings.ToValidUTF8(string(data), ".")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteRune(r)
		case r >= 32 && r != 127:
			b.WriteRune(r)
		default:
			b.WriteByte('.')
		}
		if b.Len() >= maxPreview {
			b.WriteString("...")
			break
		}
	}
	return b.String()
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

func tools() []map[string]any {
	return []map[string]any{
		{
			"name":        "serial_list_ports",
			"description": "List local serial ports. USB metadata is included when includeDetails is true and the OS exposes it.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"includeDetails": map[string]any{"type": "boolean", "default": true},
				},
			},
		},
		{
			"name":        "serial_write",
			"description": "Open a serial port, write text, hex, or base64 bytes, optionally drain, then close it.",
			"inputSchema": schemaWithData([]string{"port", "data"}, map[string]any{
				"data":          map[string]any{"type": "string", "description": "Payload to write."},
				"encoding":      map[string]any{"type": "string", "enum": []string{"text", "hex", "base64"}, "default": "text"},
				"appendNewline": map[string]any{"type": "boolean", "default": false},
				"drain":         map[string]any{"type": "boolean", "default": true},
			}),
		},
		{
			"name":        "serial_read",
			"description": "Open a serial port and collect received bytes for a bounded duration.",
			"inputSchema": schemaWithData([]string{"port"}, map[string]any{
				"durationMs": map[string]any{"type": "integer", "default": 1000, "minimum": 1, "maximum": 120000},
				"maxBytes":   map[string]any{"type": "integer", "default": 4096, "minimum": 1, "maximum": 1048576},
				"encoding":   map[string]any{"type": "string", "enum": []string{"hex", "text", "base64"}, "description": "Optional preferred data field in the response."},
			}),
		},
		{
			"name":        "serial_exchange",
			"description": "Write a frame, wait briefly, then read the reply from the same serial port.",
			"inputSchema": schemaWithData([]string{"port", "data"}, map[string]any{
				"data":              map[string]any{"type": "string", "description": "Payload to write before reading."},
				"writeEncoding":     map[string]any{"type": "string", "enum": []string{"text", "hex", "base64"}, "default": "text"},
				"readEncoding":      map[string]any{"type": "string", "enum": []string{"hex", "text", "base64"}},
				"appendNewline":     map[string]any{"type": "boolean", "default": false},
				"delayAfterWriteMs": map[string]any{"type": "integer", "default": 20, "minimum": 0, "maximum": 60000},
				"readDurationMs":    map[string]any{"type": "integer", "default": 1000, "minimum": 1, "maximum": 120000},
				"maxBytes":          map[string]any{"type": "integer", "default": 4096, "minimum": 1, "maximum": 1048576},
				"drain":             map[string]any{"type": "boolean", "default": true},
			}),
		},
		{
			"name":        "serial_monitor",
			"description": "Monitor a serial port for a bounded duration and return timestamped chunks with hex and text previews.",
			"inputSchema": schemaWithData([]string{"port"}, map[string]any{
				"durationMs": map[string]any{"type": "integer", "default": 5000, "minimum": 1, "maximum": 120000},
				"maxBytes":   map[string]any{"type": "integer", "default": 65536, "minimum": 1, "maximum": 1048576},
				"chunkBytes": map[string]any{"type": "integer", "default": 256, "minimum": 1, "maximum": 4096},
			}),
		},
		{
			"name":        "serial_signals",
			"description": "Set RTS/DTR, optionally send a break condition, and report CTS/DSR/RI/DCD modem status bits.",
			"inputSchema": schemaWithData([]string{"port"}, map[string]any{
				"breakMs": map[string]any{"type": "integer", "default": 0, "minimum": 0, "maximum": 10000},
			}),
		},
		{
			"name":        "serial_open_session",
			"description": "Open a serial port and keep it open. A background reader continuously buffers incoming bytes until the session is closed.",
			"inputSchema": schemaWithData([]string{"port"}, map[string]any{
				"maxBufferBytes": map[string]any{"type": "integer", "default": 262144, "minimum": 1024, "maximum": 16777216},
			}),
		},
		{
			"name":        "serial_write_session",
			"description": "Write text, hex, or base64 bytes to an already-open persistent serial session.",
			"inputSchema": sessionSchema([]string{"sessionId", "data"}, map[string]any{
				"data":          map[string]any{"type": "string", "description": "Payload to write."},
				"encoding":      map[string]any{"type": "string", "enum": []string{"text", "hex", "base64"}, "default": "text"},
				"appendNewline": map[string]any{"type": "boolean", "default": false},
				"drain":         map[string]any{"type": "boolean", "default": true},
			}),
		},
		{
			"name":        "serial_read_session",
			"description": "Read and clear buffered bytes from a persistent serial session. Optionally wait for new bytes without closing the port.",
			"inputSchema": sessionSchema([]string{"sessionId"}, map[string]any{
				"maxBytes": map[string]any{"type": "integer", "default": 65536, "minimum": 1, "maximum": 1048576},
				"waitMs":   map[string]any{"type": "integer", "default": 0, "minimum": 0, "maximum": 120000},
				"encoding": map[string]any{"type": "string", "enum": []string{"hex", "text", "base64"}, "description": "Optional preferred data field in the response."},
			}),
		},
		{
			"name":        "serial_list_sessions",
			"description": "List persistent serial sessions held by this MCP server process.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			"name":        "serial_close_session",
			"description": "Close a persistent serial session and release the serial port.",
			"inputSchema": sessionSchema([]string{"sessionId"}, map[string]any{}),
		},
	}
}

func schemaWithData(required []string, extra map[string]any) map[string]any {
	properties := serialProperties()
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
		"sessionId": map[string]any{"type": "string", "description": "Session ID returned by serial_open_session."},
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

func serialProperties() map[string]any {
	return map[string]any{
		"port":          map[string]any{"type": "string", "description": "Serial port name, for example COM3 or /dev/ttyUSB0."},
		"baudRate":      map[string]any{"type": "integer", "default": 115200},
		"baud":          map[string]any{"type": "integer", "description": "Alias for baudRate."},
		"dataBits":      map[string]any{"type": "integer", "default": 8, "minimum": 5, "maximum": 8},
		"parity":        map[string]any{"type": "string", "enum": []string{"none", "odd", "even", "mark", "space"}, "default": "none"},
		"stopBits":      map[string]any{"type": "string", "enum": []string{"one", "1.5", "two"}, "default": "one"},
		"readTimeoutMs": map[string]any{"type": "integer", "default": 100, "minimum": 10, "maximum": 5000},
		"rts":           map[string]any{"type": "boolean", "description": "Optional RTS line state to set after opening the port."},
		"dtr":           map[string]any{"type": "boolean", "description": "Optional DTR line state to set after opening the port."},
	}
}
