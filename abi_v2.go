package main

/*
#include <stdint.h>

extern int32_t cliproxy_plugin_init_v2(void*, void*);

static void* jshandler_init_v2_addr(void) {
	return (void*)&cliproxy_plugin_init_v2;
}
*/
import "C"

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
)

type jsHandlerV2Instance struct {
	mu           sync.RWMutex
	plugin       *jsHandlerPlugin
	shuttingDown bool
	inFlight     sync.WaitGroup
}

func initV2Symbol() unsafe.Pointer {
	return C.jshandler_init_v2_addr()
}

//export cliproxy_plugin_init_v2
func cliproxy_plugin_init_v2(host, plugin unsafe.Pointer) C.int32_t {
	instance := &jsHandlerV2Instance{}
	return C.int32_t(native.Init(host, plugin, instance.handleCall, instance.shutdown))
}

func (inst *jsHandlerV2Instance) shutdown() {
	inst.mu.Lock()
	inst.shuttingDown = true
	inst.plugin = nil
	inst.mu.Unlock()
	inst.inFlight.Wait()
}

func (inst *jsHandlerV2Instance) beginCall() (*jsHandlerPlugin, func(), error) {
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	if inst.shuttingDown {
		return nil, nil, fmt.Errorf("jshandler plugin is shutting down")
	}
	if inst.plugin == nil {
		return nil, nil, fmt.Errorf("jshandler plugin is not registered")
	}
	inst.inFlight.Add(1)
	return inst.plugin, inst.inFlight.Done, nil
}

func (inst *jsHandlerV2Instance) register(call *wire.Call) (*wire.Result, error) {
	var req abiLifecycleRequest
	if errDecode := call.Borrow(&req); errDecode != nil {
		return nil, errDecode
	}
	p, registration, errRegister := buildJSHandlerRegistration(req)
	if errRegister != nil {
		return nil, errRegister
	}
	inst.mu.Lock()
	if inst.shuttingDown {
		inst.mu.Unlock()
		return nil, fmt.Errorf("jshandler plugin is shutting down")
	}
	inst.plugin = p
	inst.mu.Unlock()
	return &wire.Result{Data: registration}, nil
}

func (inst *jsHandlerV2Instance) handleCall(call *wire.Call) (*wire.Result, error) {
	method := call.Method()
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		return inst.register(call)
	case pluginabi.MethodPluginQuiesce:
		return nil, nil
	}

	p, done, errPlugin := inst.beginCall()
	if errPlugin != nil {
		return nil, errPlugin
	}
	defer done()

	hostClient := call.HostClient()
	ctx := context.Background()

	switch method {
	case pluginabi.MethodRequestInterceptBefore:
		return inst.handleRequestIntercept(ctx, p, call, hostClient, "on_before_request")
	case pluginabi.MethodRequestInterceptAfter:
		return inst.handleRequestIntercept(ctx, p, call, hostClient, "on_after_auth_request")
	case pluginabi.MethodResponseInterceptAfter:
		var req abiResponseInterceptRequest
		if errDecode := call.Borrow(&req); errDecode != nil {
			return nil, errDecode
		}
		resp, errCall := p.interceptResponse(ctx, req.ResponseInterceptRequest, newV2HostJSConsoleLogger(hostClient, req.HostCallbackID))
		if errCall != nil {
			return nil, errCall
		}
		reuseBody := len(req.Body) > 0 && bytes.Equal(resp.Body, req.Body)
		if reuseBody {
			resp.Body = nil
		}
		return &wire.Result{Data: resp, ReuseBody: reuseBody}, nil
	case pluginabi.MethodResponseInterceptStreamChunk:
		var req abiStreamChunkInterceptRequest
		if errDecode := call.Borrow(&req); errDecode != nil {
			return nil, errDecode
		}
		resp, errCall := p.interceptStreamChunk(ctx, req.StreamChunkInterceptRequest, newV2HostJSConsoleLogger(hostClient, req.HostCallbackID))
		if errCall != nil {
			return nil, errCall
		}
		reuseBody := !resp.DropChunk && len(req.Body) > 0 && bytes.Equal(resp.Body, req.Body)
		if reuseBody {
			resp.Body = nil
		}
		return &wire.Result{Data: resp, ReuseBody: reuseBody}, nil
	default:
		return nil, pluginabi.NewError("unknown_method", "unknown method: "+method)
	}
}

func (inst *jsHandlerV2Instance) handleRequestIntercept(
	ctx context.Context,
	p *jsHandlerPlugin,
	call *wire.Call,
	hostClient wire.HostClient,
	hookName string,
) (*wire.Result, error) {
	var req abiRequestInterceptRequest
	if errDecode := call.Borrow(&req); errDecode != nil {
		return nil, errDecode
	}
	resp, errCall := p.interceptRequest(ctx, req.RequestInterceptRequest, hookName, newV2HostJSConsoleLogger(hostClient, req.HostCallbackID))
	if errCall != nil {
		return nil, errCall
	}
	reuseBody := !resp.Terminate && len(resp.Edits)+len(resp.BodyEdits) == 0 && len(req.Body) > 0 && bytes.Equal(resp.Body, req.Body)
	if reuseBody {
		resp.Body = nil
	}
	return &wire.Result{Data: resp, ReuseBody: reuseBody}, nil
}

func newV2HostJSConsoleLogger(hostClient wire.HostClient, hostCallbackID string) jsConsoleLogger {
	return newJSConsoleLoggerWithFallback(func(message string) error {
		return hostClient.Do(pluginabi.MethodHostLog, newHostLogRequest(hostCallbackID, message), nil, false)
	})
}
