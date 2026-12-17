package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

func callV2MethodErr(inst *jsHandlerV2Instance, method string, in any, hostInvoke wire.InvokeFunc) (*wire.Frame, error) {
	key, ok := wire.Lookup(wire.Plugin, method)
	if !ok {
		return nil, wire.ErrInvalid
	}
	reqFrame, errEncode := wire.Encode(key, wire.Request, in)
	if errEncode != nil {
		return nil, errEncode
	}
	return wire.Handle(reqFrame, hostInvoke, inst.handleCall)
}

func callV2Method(t *testing.T, inst *jsHandlerV2Instance, method string, in any, hostInvoke wire.InvokeFunc) *wire.Frame {
	t.Helper()
	respFrame, errHandle := callV2MethodErr(inst, method, in, hostInvoke)
	if errHandle != nil {
		t.Fatalf("callV2Method(%s) error = %v", method, errHandle)
	}
	return respFrame
}

func TestABIV2RegistrationCapabilitiesAndSchemaVersion(t *testing.T) {
	inst := &jsHandlerV2Instance{}
	respFrame := callV2Method(t, inst, pluginabi.MethodPluginRegister, abiLifecycleRequest{
		ConfigYAML:    []byte("timeout: 2s\n"),
		PluginDir:     t.TempDir(),
		SchemaVersion: pluginabi.SchemaVersion,
	}, nil)

	var rawResult map[string]any
	if errDecode := wire.Decode(respFrame, &rawResult); errDecode != nil {
		t.Fatalf("wire.Decode(map) error = %v", errDecode)
	}
	caps, okCaps := rawResult["capabilities"].(map[string]any)
	if !okCaps {
		t.Fatalf("registration capabilities = %#v, want map", rawResult["capabilities"])
	}
	if enabled, _ := caps["response_stream_interceptor"].(bool); !enabled {
		t.Fatalf("response_stream_interceptor capability was not advertised: %#v", caps)
	}
	if _, exists := caps["stream_chunk_interceptor"]; exists {
		t.Fatalf("legacy stream_chunk_interceptor field should not be advertised: %#v", caps)
	}

	var reg abiRegistration
	if errDecode := wire.Decode(respFrame, &reg); errDecode != nil {
		t.Fatalf("wire.Decode(abiRegistration) error = %v", errDecode)
	}
	if reg.SchemaVersion != 1 {
		t.Fatalf("registration schema_version = %d, want 1", reg.SchemaVersion)
	}
	if reg.Metadata.Name != pluginName {
		t.Fatalf("registration metadata.Name = %q, want %q", reg.Metadata.Name, pluginName)
	}
	if !reg.Capabilities.RequestInterceptor || !reg.Capabilities.ResponseInterceptor || !reg.Capabilities.StreamChunkInterceptor {
		t.Fatalf("registration capabilities = %+v, want all true", reg.Capabilities)
	}
}

func TestABIV2LifecycleQuiesceUnknownAndShutdown(t *testing.T) {
	inst := &jsHandlerV2Instance{}

	// Calling before registration returns a failure frame.
	unregFrame := callV2Method(t, inst, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{}, nil)
	if unregFrame.Kind != wire.Failure {
		t.Fatalf("unregistered call kind = %d, want Failure", unregFrame.Kind)
	}

	// Quiesce succeeds even before registration and does not shut down the instance.
	quiesceFrame := callV2Method(t, inst, pluginabi.MethodPluginQuiesce, struct{}{}, nil)
	if quiesceFrame.Kind != wire.Success {
		t.Fatalf("quiesce call kind = %d, want Success", quiesceFrame.Kind)
	}

	// Register succeeds after quiesce.
	regFrame := callV2Method(t, inst, pluginabi.MethodPluginRegister, abiLifecycleRequest{
		PluginDir: t.TempDir(),
	}, nil)
	if regFrame.Kind != wire.Success {
		t.Fatalf("register call kind = %d, want Success", regFrame.Kind)
	}

	// Unknown method returns structured unknown_method error.
	unknownFrame := callV2Method(t, inst, pluginabi.MethodUsageHandle, pluginapi.UsageRecord{}, nil)
	if unknownFrame.Kind != wire.Failure {
		t.Fatalf("unknown method kind = %d, want Failure", unknownFrame.Kind)
	}
	var abiErr *pluginabi.Error
	errUnknown := wire.Decode(unknownFrame, &struct{}{})
	if !errors.As(errUnknown, &abiErr) || abiErr.Code != "unknown_method" {
		t.Fatalf("unknown method error = %v, want unknown_method *pluginabi.Error", errUnknown)
	}

	// Shutdown rejects subsequent calls and registrations.
	inst.shutdown()
	afterShutdown := callV2Method(t, inst, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{}, nil)
	if afterShutdown.Kind != wire.Failure {
		t.Fatalf("post-shutdown call kind = %d, want Failure", afterShutdown.Kind)
	}
	reRegisterAfterShutdown := callV2Method(t, inst, pluginabi.MethodPluginRegister, abiLifecycleRequest{
		PluginDir: t.TempDir(),
	}, nil)
	if reRegisterAfterShutdown.Kind != wire.Failure {
		t.Fatalf("post-shutdown register kind = %d, want Failure", reRegisterAfterShutdown.Kind)
	}
}

func TestABIV2InterceptorsReuseBodyAndHostLog(t *testing.T) {
	pluginDir := t.TempDir()
	scriptPath := filepath.Join(pluginDir, "handler.js")
	script := `
function on_before_request(ctx) {
    console.log("before:" + ctx.model);
    if (ctx.model === "block-me") {
        return {
            terminate: true,
            status_code: 429,
            response_headers: { "Content-Type": "application/json" },
            response_body: JSON.stringify({ error: "blocked" })
        };
    }
    if (ctx.model === "modify-me") {
        ctx.body = ctx.body.replace("old", "new");
        ctx.headers["X-Modified"] = "yes";
        return ctx;
    }
    ctx.headers["X-Touched"] = "header-only";
    return ctx;
}

function on_after_auth_request(ctx) {
    if (ctx.to_format === "codex") {
        ctx.headers["X-Route"] = ctx.source_format + "->" + ctx.to_format;
    }
    return ctx;
}

function on_after_nonstream_response(ctx) {
    if (ctx.body.indexOf("rewrite") >= 0) {
        return { body: ctx.body + "|rewritten", headers: { "X-Resp": "changed" } };
    }
    return { headers: { "X-Resp": "same" } };
}

function on_after_stream_response(ctx) {
    if (ctx.chunk === "drop-me") {
        return { chunk: "" };
    }
    if (ctx.chunk === "keep-me") {
        return ctx;
    }
    return { chunk: ctx.chunk + "|hist=" + ctx.history_chunks.length + "|req=" + ctx.req.body };
}
`
	if errWrite := os.WriteFile(scriptPath, []byte(script), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	inst := &jsHandlerV2Instance{}
	configYAML := []byte("script_paths:\n  - ./handler.js\ntimeout: 2s\n")
	regFrame := callV2Method(t, inst, pluginabi.MethodPluginRegister, abiLifecycleRequest{
		ConfigYAML: configYAML,
		PluginDir:  pluginDir,
	}, nil)
	if regFrame.Kind != wire.Success {
		t.Fatalf("register failed: %v", wire.Decode(regFrame, &abiRegistration{}))
	}

	var (
		logMu   sync.Mutex
		logReqs []abiHostLogRequest
	)
	hostInvoke := func(f *wire.Frame, _ func(*wire.Frame) error) error {
		if f.Key.Direction != wire.Host || f.Key.Name() != pluginabi.MethodHostLog {
			t.Errorf("unexpected host callback key: %+v", f.Key)
			return wire.ErrInvalid
		}
		var logReq abiHostLogRequest
		if errDecode := wire.Decode(f, &logReq); errDecode != nil {
			return errDecode
		}
		logMu.Lock()
		logReqs = append(logReqs, logReq)
		logMu.Unlock()
		return nil
	}

	// 1. Unmodified request body uses ReuseBody=true and transfers zero body segments.
	unchangedFrame := callV2Method(t, inst, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			SourceFormat: "openai",
			Model:        "pass-through",
			Headers:      http.Header{"X-In": []string{"1"}},
			Body:         []byte(`{"msg":"keep"}`),
		},
		HostCallbackID: "cb-1",
	}, hostInvoke)
	unchangedMsg, errMsg := unchangedFrame.Message()
	if errMsg != nil {
		t.Fatalf("unchangedFrame.Message() error = %v", errMsg)
	}
	if !unchangedMsg.GetReuseBody() {
		t.Fatal("unchanged request ReuseBody = false, want true")
	}
	if len(unchangedFrame.Segments) != 0 {
		t.Fatalf("unchanged request Segments = %d, want 0", len(unchangedFrame.Segments))
	}
	var unchangedResp pluginapi.RequestInterceptResponse
	if errDecode := wire.Decode(unchangedFrame, &unchangedResp); errDecode != nil {
		t.Fatalf("wire.Decode(unchanged) error = %v", errDecode)
	}
	if unchangedResp.Body != nil {
		t.Fatalf("unchanged wire Body = %q, want nil when ReuseBody is set", unchangedResp.Body)
	}
	if got := unchangedResp.Headers.Get("X-Touched"); got != "header-only" {
		t.Fatalf("unchanged X-Touched = %q, want header-only", got)
	}

	// Verify host.log callback arrived with expected payload.
	logMu.Lock()
	if len(logReqs) != 1 || logReqs[0].HostCallbackID != "cb-1" || logReqs[0].Level != "info" ||
		logReqs[0].Message != "JS console log: before:pass-through" || logReqs[0].Fields["plugin_id"] != pluginName {
		t.Fatalf("unexpected host.log requests: %#v", logReqs)
	}
	logMu.Unlock()

	// 2. Modified request body returns new body segment with ReuseBody=false.
	modifiedFrame := callV2Method(t, inst, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			SourceFormat: "openai",
			Model:        "modify-me",
			Headers:      http.Header{},
			Body:         []byte(`{"msg":"old"}`),
		},
	}, hostInvoke)
	modifiedMsg, errMsgMod := modifiedFrame.Message()
	if errMsgMod != nil {
		t.Fatalf("modifiedFrame.Message() error = %v", errMsgMod)
	}
	if modifiedMsg.GetReuseBody() {
		t.Fatal("modified request ReuseBody = true, want false")
	}
	var modifiedResp pluginapi.RequestInterceptResponse
	if errDecode := wire.Decode(modifiedFrame, &modifiedResp); errDecode != nil {
		t.Fatalf("wire.Decode(modified) error = %v", errDecode)
	}
	if got := string(modifiedResp.Body); got != `{"msg":"new"}` {
		t.Fatalf("modified Body = %q, want %q", got, `{"msg":"new"}`)
	}
	if got := modifiedResp.Headers.Get("X-Modified"); got != "yes" {
		t.Fatalf("modified X-Modified = %q, want yes", got)
	}

	// 3. Terminated request must never set ReuseBody=true.
	termFrame := callV2Method(t, inst, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			SourceFormat: "openai",
			Model:        "block-me",
			Body:         []byte(`{"msg":"blocked"}`),
		},
	}, hostInvoke)
	termMsg, errMsgTerm := termFrame.Message()
	if errMsgTerm != nil {
		t.Fatalf("termFrame.Message() error = %v", errMsgTerm)
	}
	if termMsg.GetReuseBody() {
		t.Fatal("terminated request ReuseBody = true, want false")
	}
	var termResp pluginapi.RequestInterceptResponse
	if errDecode := wire.Decode(termFrame, &termResp); errDecode != nil {
		t.Fatalf("wire.Decode(term) error = %v", errDecode)
	}
	if !termResp.Terminate || termResp.StatusCode != http.StatusTooManyRequests || string(termResp.ResponseBody) != `{"error":"blocked"}` {
		t.Fatalf("terminated response = %+v", termResp)
	}

	// 4. After-auth request receives ToFormat and reuses unmodified body.
	afterAuthFrame := callV2Method(t, inst, pluginabi.MethodRequestInterceptAfter, abiRequestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			SourceFormat: "openai",
			ToFormat:     "codex",
			Model:        "gpt-test",
			Body:         []byte(`{"model":"gpt-test"}`),
		},
	}, hostInvoke)
	afterAuthMsg, errMsgAfter := afterAuthFrame.Message()
	if errMsgAfter != nil {
		t.Fatalf("afterAuthFrame.Message() error = %v", errMsgAfter)
	}
	if !afterAuthMsg.GetReuseBody() {
		t.Fatal("after-auth unchanged body ReuseBody = false, want true")
	}
	var afterAuthResp pluginapi.RequestInterceptResponse
	if errDecode := wire.Decode(afterAuthFrame, &afterAuthResp); errDecode != nil {
		t.Fatalf("wire.Decode(afterAuth) error = %v", errDecode)
	}
	if got := afterAuthResp.Headers.Get("X-Route"); got != "openai->codex" {
		t.Fatalf("after-auth X-Route = %q, want openai->codex", got)
	}

	// 5. Response interceptor: modified vs unmodified ReuseBody.
	respModFrame := callV2Method(t, inst, pluginabi.MethodResponseInterceptAfter, abiResponseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			SourceFormat: "openai",
			Model:        "gpt-test",
			Body:         []byte("please rewrite"),
		},
	}, hostInvoke)
	respModMsg, errRespModMsg := respModFrame.Message()
	if errRespModMsg != nil || respModMsg.GetReuseBody() {
		t.Fatalf("modified response ReuseBody = %v (err=%v), want false", respModMsg.GetReuseBody(), errRespModMsg)
	}
	var respMod pluginapi.ResponseInterceptResponse
	if errDecode := wire.Decode(respModFrame, &respMod); errDecode != nil {
		t.Fatalf("wire.Decode(respMod) error = %v", errDecode)
	}
	if string(respMod.Body) != "please rewrite|rewritten" || respMod.Headers.Get("X-Resp") != "changed" {
		t.Fatalf("modified response = %+v", respMod)
	}

	respSameFrame := callV2Method(t, inst, pluginabi.MethodResponseInterceptAfter, abiResponseInterceptRequest{
		ResponseInterceptRequest: pluginapi.ResponseInterceptRequest{
			SourceFormat: "openai",
			Model:        "gpt-test",
			Body:         []byte("unchanged"),
		},
	}, hostInvoke)
	respSameMsg, errRespSameMsg := respSameFrame.Message()
	if errRespSameMsg != nil || !respSameMsg.GetReuseBody() {
		t.Fatalf("unchanged response ReuseBody = %v (err=%v), want true", respSameMsg.GetReuseBody(), errRespSameMsg)
	}

	// 6. Stream chunk interceptor: modified with history_chunks & req.body, unmodified ReuseBody, and DropChunk.
	chunkModFrame := callV2Method(t, inst, pluginabi.MethodResponseInterceptStreamChunk, abiStreamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			SourceFormat:  "openai",
			Model:         "gpt-test",
			RequestBody:   []byte("req-payload"),
			Body:          []byte("chunk-1"),
			HistoryChunks: [][]byte{[]byte("prev-0")},
			ChunkIndex:    1,
		},
	}, hostInvoke)
	var chunkMod pluginapi.StreamChunkInterceptResponse
	if errDecode := wire.Decode(chunkModFrame, &chunkMod); errDecode != nil {
		t.Fatalf("wire.Decode(chunkMod) error = %v", errDecode)
	}
	if got := string(chunkMod.Body); got != "chunk-1|hist=1|req=req-payload" {
		t.Fatalf("modified chunk Body = %q, want %q", got, "chunk-1|hist=1|req=req-payload")
	}

	chunkKeepFrame := callV2Method(t, inst, pluginabi.MethodResponseInterceptStreamChunk, abiStreamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			SourceFormat: "openai",
			Body:         []byte("keep-me"),
			ChunkIndex:   2,
		},
	}, hostInvoke)
	chunkKeepMsg, errChunkKeepMsg := chunkKeepFrame.Message()
	if errChunkKeepMsg != nil || !chunkKeepMsg.GetReuseBody() {
		t.Fatalf("unchanged chunk ReuseBody = %v (err=%v), want true", chunkKeepMsg.GetReuseBody(), errChunkKeepMsg)
	}

	chunkDropFrame := callV2Method(t, inst, pluginabi.MethodResponseInterceptStreamChunk, abiStreamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			SourceFormat: "openai",
			Body:         []byte("drop-me"),
			ChunkIndex:   3,
		},
	}, hostInvoke)
	chunkDropMsg, errChunkDropMsg := chunkDropFrame.Message()
	if errChunkDropMsg != nil || chunkDropMsg.GetReuseBody() {
		t.Fatalf("dropped chunk ReuseBody = %v (err=%v), want false", chunkDropMsg.GetReuseBody(), errChunkDropMsg)
	}
	var chunkDrop pluginapi.StreamChunkInterceptResponse
	if errDecode := wire.Decode(chunkDropFrame, &chunkDrop); errDecode != nil {
		t.Fatalf("wire.Decode(chunkDrop) error = %v", errDecode)
	}
	if !chunkDrop.DropChunk {
		t.Fatal("dropped chunk DropChunk = false, want true")
	}

	// Header-init chunk does not set ReuseBody or DropChunk.
	headerInitFrame := callV2Method(t, inst, pluginabi.MethodResponseInterceptStreamChunk, abiStreamChunkInterceptRequest{
		StreamChunkInterceptRequest: pluginapi.StreamChunkInterceptRequest{
			SourceFormat: "openai",
			ChunkIndex:   pluginapi.StreamChunkHeaderInitIndex,
		},
	}, hostInvoke)
	headerInitMsg, errHeaderInitMsg := headerInitFrame.Message()
	if errHeaderInitMsg != nil || headerInitMsg.GetReuseBody() {
		t.Fatalf("header-init ReuseBody = %v (err=%v), want false", headerInitMsg.GetReuseBody(), errHeaderInitMsg)
	}
	var headerInitResp pluginapi.StreamChunkInterceptResponse
	if errDecode := wire.Decode(headerInitFrame, &headerInitResp); errDecode != nil {
		t.Fatalf("wire.Decode(headerInit) error = %v", errDecode)
	}
	if headerInitResp.DropChunk {
		t.Fatal("header-init DropChunk = true, want false")
	}
}

func TestABIV2HostLogFallsBackToLocalLoggerOnError(t *testing.T) {
	var out bytes.Buffer
	logger := log.StandardLogger()
	originalOut := logger.Out
	originalFormatter := logger.Formatter
	originalLevel := logger.Level
	log.SetOutput(&out)
	log.SetFormatter(&log.TextFormatter{
		DisableColors:    true,
		DisableTimestamp: true,
	})
	log.SetLevel(log.InfoLevel)
	defer func() {
		log.SetOutput(originalOut)
		log.SetFormatter(originalFormatter)
		log.SetLevel(originalLevel)
	}()

	pluginDir := t.TempDir()
	scriptPath := filepath.Join(pluginDir, "log.js")
	if errWrite := os.WriteFile(scriptPath, []byte(`function on_before_request(ctx) { console.log("fallback-test"); return ctx; }
`), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	inst := &jsHandlerV2Instance{}
	_ = callV2Method(t, inst, pluginabi.MethodPluginRegister, abiLifecycleRequest{
		ConfigYAML: []byte("script_paths:\n  - ./log.js\n"),
		PluginDir:  pluginDir,
	}, nil)

	failingHost := func(_ *wire.Frame, _ func(*wire.Frame) error) error {
		return errors.New("host log unavailable")
	}
	respFrame := callV2Method(t, inst, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			Body: []byte(`{"ok":true}`),
		},
	}, failingHost)
	if respFrame.Kind != wire.Success {
		t.Fatalf("intercept call kind = %d, want Success despite host.log failure", respFrame.Kind)
	}
	if !strings.Contains(out.String(), "JS console log: fallback-test") {
		t.Fatalf("local logger output = %q, want fallback JS console log", out.String())
	}
}

func TestABIV2PreflightProbeInitAndClose(t *testing.T) {
	probe, errProbe := native.Open(initV2Symbol(), nil)
	if errProbe != nil {
		t.Fatalf("native.Open(probe) error = %v", errProbe)
	}
	probe.Close()
}

func TestABIV2NativeBridgeRoundTrip(t *testing.T) {
	pluginDir := t.TempDir()
	scriptPath := filepath.Join(pluginDir, "native.js")
	script := `
function on_before_request(ctx) {
    console.log("native-v2:" + ctx.model);
    ctx.body = ctx.body.replace("ping", "pong");
    ctx.headers["X-ABI"] = "v2";
    return ctx;
}
`
	if errWrite := os.WriteFile(scriptPath, []byte(script), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}

	var (
		logMu    sync.Mutex
		hostLogs []abiHostLogRequest
	)
	client, errOpen := native.Open(initV2Symbol(), func(in *wire.Frame) (*wire.Frame, error) {
		if in.Key.Direction == wire.Host && in.Key.Name() == pluginabi.MethodHostLog {
			var logReq abiHostLogRequest
			if errDecode := wire.Decode(in, &logReq); errDecode != nil {
				return nil, errDecode
			}
			logMu.Lock()
			hostLogs = append(hostLogs, logReq)
			logMu.Unlock()
			return nil, nil
		}
		return nil, pluginabi.NewError("unsupported_host_method", "unsupported: "+in.Key.Name())
	})
	if errOpen != nil {
		t.Fatalf("native.Open() error = %v", errOpen)
	}
	defer client.Close()

	invoke := func(method string, in any, out any) {
		t.Helper()
		k, ok := wire.Lookup(wire.Plugin, method)
		if !ok {
			t.Fatalf("wire.Lookup(%q) failed", method)
		}
		f, errEncode := wire.Encode(k, wire.Request, in)
		if errEncode != nil {
			t.Fatalf("wire.Encode(%s) error = %v", method, errEncode)
		}
		errCall := client.Call(f, func(reply *wire.Frame) error {
			if out == nil {
				return nil
			}
			return wire.Decode(reply, out)
		})
		if errCall != nil {
			t.Fatalf("client.Call(%s) error = %v", method, errCall)
		}
	}

	var reg abiRegistration
	invoke(pluginabi.MethodPluginRegister, abiLifecycleRequest{
		ConfigYAML:    []byte("script_paths:\n  - ./native.js\n"),
		PluginDir:     pluginDir,
		SchemaVersion: pluginabi.SchemaVersion,
	}, &reg)
	if reg.SchemaVersion != 1 || !reg.Capabilities.RequestInterceptor || !reg.Capabilities.StreamChunkInterceptor {
		t.Fatalf("native registration = %+v", reg)
	}

	var reqResp pluginapi.RequestInterceptResponse
	invoke(pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			SourceFormat: "openai",
			Model:        "gpt-5.5",
			Headers:      http.Header{},
			Body:         []byte(`{"text":"ping"}`),
		},
		HostCallbackID: "native-cb-1",
	}, &reqResp)
	if string(reqResp.Body) != `{"text":"pong"}` || reqResp.Headers.Get("X-ABI") != "v2" {
		t.Fatalf("native intercept response = %+v", reqResp)
	}

	logMu.Lock()
	if len(hostLogs) != 1 || hostLogs[0].HostCallbackID != "native-cb-1" || hostLogs[0].Message != "JS console log: native-v2:gpt-5.5" {
		t.Fatalf("native host logs = %#v", hostLogs)
	}
	logMu.Unlock()

	invoke(pluginabi.MethodPluginQuiesce, struct{}{}, nil)
	invoke(pluginabi.MethodPluginReconfigure, abiLifecycleRequest{
		ConfigYAML: []byte("timeout: 500ms\n"),
		PluginDir:  pluginDir,
	}, &reg)
	if reg.SchemaVersion != 1 {
		t.Fatalf("reconfigured schema_version = %d, want 1", reg.SchemaVersion)
	}
}

func TestABIV2ShutdownWaitsForInFlightCallAndIsolatesInstances(t *testing.T) {
	pluginDir := t.TempDir()
	scriptPath := filepath.Join(pluginDir, "sync.js")
	if errWrite := os.WriteFile(scriptPath, []byte(`function on_before_request(ctx) { console.log("sync-call"); return ctx; }
`), 0o600); errWrite != nil {
		t.Fatalf("os.WriteFile() error = %v", errWrite)
	}
	configYAML := []byte("script_paths:\n  - ./sync.js\ntimeout: 2s\n")

	instA := &jsHandlerV2Instance{}
	instB := &jsHandlerV2Instance{}
	if frame := callV2Method(t, instA, pluginabi.MethodPluginRegister, abiLifecycleRequest{ConfigYAML: configYAML, PluginDir: pluginDir}, nil); frame.Kind != wire.Success {
		t.Fatalf("instA register failed")
	}
	if frame := callV2Method(t, instB, pluginabi.MethodPluginRegister, abiLifecycleRequest{ConfigYAML: configYAML, PluginDir: pluginDir}, nil); frame.Kind != wire.Success {
		t.Fatalf("instB register failed")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	blockingHost := func(_ *wire.Frame, _ func(*wire.Frame) error) error {
		enterOnce.Do(func() { close(entered) })
		<-release
		return nil
	}

	type callResult struct {
		frame *wire.Frame
		err   error
	}
	callDone := make(chan callResult, 1)
	go func() {
		frame, errCall := callV2MethodErr(instA, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
			RequestInterceptRequest: pluginapi.RequestInterceptRequest{
				Body: []byte(`{"ok":true}`),
			},
		}, blockingHost)
		callDone <- callResult{frame: frame, err: errCall}
	}()

	<-entered

	shutdownDone := make(chan struct{})
	go func() {
		instA.shutdown()
		close(shutdownDone)
	}()

	// Concurrent reconfigure and intercept on instB must remain unaffected by instA shutting down.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			respFrame, errCall := callV2MethodErr(instB, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
				RequestInterceptRequest: pluginapi.RequestInterceptRequest{
					Body: []byte(`{"peer":true}`),
				},
			}, func(_ *wire.Frame, _ func(*wire.Frame) error) error { return nil })
			if errCall != nil || respFrame.Kind != wire.Success {
				t.Errorf("instB call err = %v, frame = %+v, want Success", errCall, respFrame)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		reconfFrame, errReconf := callV2MethodErr(instB, pluginabi.MethodPluginReconfigure, abiLifecycleRequest{
			ConfigYAML: configYAML,
			PluginDir:  pluginDir,
		}, nil)
		if errReconf != nil || reconfFrame.Kind != wire.Success {
			t.Errorf("instB reconfigure err = %v, frame = %+v, want Success", errReconf, reconfFrame)
		}
	}()
	wg.Wait()

	select {
	case <-shutdownDone:
		t.Fatal("instA.shutdown() returned while an in-flight call was still running")
	default:
	}

	close(release)
	res := <-callDone
	if res.err != nil || res.frame.Kind != wire.Success {
		t.Fatalf("in-flight call err = %v, frame = %+v, want Success", res.err, res.frame)
	}
	<-shutdownDone

	// instB still works after instA has fully shut down.
	if frame := callV2Method(t, instB, pluginabi.MethodRequestInterceptBefore, abiRequestInterceptRequest{
		RequestInterceptRequest: pluginapi.RequestInterceptRequest{
			Body: []byte(`{"after":true}`),
		},
	}, func(_ *wire.Frame, _ func(*wire.Frame) error) error { return nil }); frame.Kind != wire.Success {
		t.Fatalf("instB call after instA shutdown kind = %d, want Success", frame.Kind)
	}
	instB.shutdown()
}
