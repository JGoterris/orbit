// Package ipc lets other processes talk to a running orbit: a JSON-RPC 2.0 server over a local socket (one
// message per line), a client, and a supervisor that mirrors a remote one, which is what the TUI becomes when the
// services run in an `orbit daemon`.
package ipc

import (
	"bufio"
	"encoding/json"
	"io"

	"github.com/JGoterris/orbit/internal/config"
	"github.com/JGoterris/orbit/internal/core/supervisor"
	"github.com/JGoterris/orbit/internal/plugins"
)

// Protocol is bumped when a request or notification changes incompatibly.
const Protocol = 6

// Requests (params → result):
//
//	hello                                  → Hello
//	snapshot                               → []ServiceState
//	logs {service?, limit?, sinceSeq?}     → []Line
//	start|stop|restart|toggle {services, noDependents?, keepAdopted?} → {ok}   (groups are expanded)
//	startAll | stopAll                     → {ok}
//	toggleWatch {service}                  → {watch: "paused"|"active"|null}
//	clearLogs {service?}                   → {ok}
//	history {service, since?}              → []Bucket   cpu / memory in 10 s buckets, `since` = ms back
//	reload {profiles?}                     → {ok, diff, config}  re-reads and applies orbit.yaml (optionally switching profiles)
//	subscribe {states?, logs?, services?}  → {ok, snapshot}  every notification after it is newer than the snapshot
//	shutdown {how: "stop"|"detach"}        → {ok}      the server exits afterwards
//	plugins                                → PluginsState
//	pluginData {plugin, data}              → ViewData   data: ViewDataParams
//	pluginAction {plugin, data}            → InvokeResult   data: InvokeParams
//	pluginOptions {plugin, data}           → []Option   data: OptionsParams
//	pluginSections {plugin, data}          → []Section  data: SectionsParams
//
// Notifications (server → client): state {name, state}, log Line, cleared {service?},
// config {config, diff} (a reload happened), configPending {pending} (orbit.yaml changed on disk, not applied),
// plugin PluginNotice (a plugin asked for a redraw, showed a toast, changed its badges or its status).
const (
	MethodHello       = "hello"
	MethodSnapshot    = "snapshot"
	MethodLogs        = "logs"
	MethodStart       = "start"
	MethodStop        = "stop"
	MethodRestart     = "restart"
	MethodToggle      = "toggle"
	MethodStartAll    = "startAll"
	MethodStopAll     = "stopAll"
	MethodToggleWatch = "toggleWatch"
	MethodClearLogs   = "clearLogs"
	MethodHistory     = "history"
	MethodReload      = "reload"
	MethodSubscribe   = "subscribe"
	MethodShutdown    = "shutdown"

	MethodPlugins        = "plugins"
	MethodPluginData     = "pluginData"
	MethodPluginAction   = "pluginAction"
	MethodPluginOptions  = "pluginOptions"
	MethodPluginSections = "pluginSections"
)

// Notification methods.
const (
	NotifyState         = "state"
	NotifyLog           = "log"
	NotifyCleared       = "cleared"
	NotifyConfig        = "config"
	NotifyConfigPending = "configPending"
	NotifyPlugin        = "plugin"
)

// PluginsState is the answer to the plugins request: the plugins of the project and what they show.
type PluginsState struct {
	Plugins []plugins.Info                   `json:"plugins"`
	Badges  map[string][]plugins.TaggedBadge `json:"badges"`
}

// PluginNotice is the notification of something a plugin did. A change of badges carries all of them and a change
// of status the plugins as they are now, so a client does not have to ask.
type PluginNotice struct {
	plugins.Update
	Badges  map[string][]plugins.TaggedBadge `json:"badges,omitempty"`
	Plugins []plugins.Info                   `json:"plugins,omitempty"`
}

// JSON-RPC error codes.
const (
	ErrParse    = -32700
	ErrInvalid  = -32600
	ErrMethod   = -32601
	ErrParams   = -32602
	ErrInternal = -32603
)

// Hello is the answer to the first request: who is serving and what.
type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	Pid      int    `json:"pid"`
	// Daemon is false for a TUI (--no-daemon) or `orbit up`
	Daemon   bool                `json:"daemon,omitempty"`
	StateDir string              `json:"stateDir"`
	Config   *config.OrbitConfig `json:"config"`
	// Pending: orbit.yaml changed on disk and nobody applied it yet
	Pending *supervisor.PendingConfig `json:"pending,omitempty"`
	// Plugins and Badges are the plugins of the project and what they show
	Plugins []plugins.Info                   `json:"plugins,omitempty"`
	Badges  map[string][]plugins.TaggedBadge `json:"badges,omitempty"`
}

// RPCError is the error member of a response.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return e.Message }

// Message is any JSON-RPC message: a request, a response or a notification.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// IsResponse: it answers a request of ours.
func (m *Message) IsResponse() bool {
	return m.ID != nil && m.Method == "" && (m.Result != nil || m.Error != nil)
}

// maxIPCMessage bounds a single JSON-RPC line so a misbehaving peer cannot exhaust memory.
const maxIPCMessage = 32 << 20

func encode(m Message) []byte {
	m.JSONRPC = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		b, _ = json.Marshal(Message{JSONRPC: "2.0", ID: m.ID, Error: &RPCError{Code: ErrInternal, Message: err.Error()}})
	}
	return append(b, '\n')
}

func notification(method string, params any) []byte {
	raw, err := json.Marshal(params)
	if err != nil {
		raw = []byte("{}")
	}
	return encode(Message{Method: method, Params: raw})
}

func readBoundedLine(br *bufio.Reader, limit int) (line []byte, oversized bool, err error) {
	var buf []byte
	for {
		frag, rerr := br.ReadSlice('\n')
		if !oversized {
			if len(buf)+len(frag) > limit {
				oversized = true
				buf = nil
			} else if len(buf) == 0 && rerr == nil {
				return frag, false, nil
			} else {
				buf = append(buf, frag...)
			}
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		return buf, oversized, rerr
	}
}

// readMessages calls onMessage for every JSON object line of r and onBad for the lines that are not one, until the
// stream ends.
func readMessages(r io.Reader, onMessage func(Message), onBad func()) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, oversized, err := readBoundedLine(br, maxIPCMessage)
		if oversized {
			if onBad != nil {
				onBad()
			}
		} else if len(line) > 0 {
			trimmed := trimSpace(line)
			if len(trimmed) > 0 {
				var m Message
				if trimmed[0] != '{' || json.Unmarshal(trimmed, &m) != nil {
					if onBad != nil {
						onBad()
					}
				} else {
					onMessage(m)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func trimSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r' || b[0] == '\n') {
		b = b[1:]
	}
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t' || b[len(b)-1] == '\r' || b[len(b)-1] == '\n') {
		b = b[:len(b)-1]
	}
	return b
}
