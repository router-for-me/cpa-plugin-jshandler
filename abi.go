package main

import (
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// jsHandlerSchemaVersion pins the RPC schema version advertised at registration.
// Schema versions 3 and 5 omit the per-chunk request bodies and history chunks that
// on_after_stream_response exposes to scripts, and hosts v7.2.8 through v7.2.102
// reject schema versions newer than 1. Hosts honor request termination regardless
// of the advertised schema version.
const jsHandlerSchemaVersion uint32 = 1

type abiLifecycleRequest struct {
	ConfigYAML         []byte `json:"config_yaml"`
	PluginDir          string `json:"plugin_dir,omitempty"`
	SchemaVersion      uint32 `json:"schema_version,omitempty"`
	MultiAuthProviders bool   `json:"multi_auth_providers,omitempty"`
}

type abiRequestInterceptRequest struct {
	pluginapi.RequestInterceptRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type abiResponseInterceptRequest struct {
	pluginapi.ResponseInterceptRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type abiStreamChunkInterceptRequest struct {
	pluginapi.StreamChunkInterceptRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type abiHostLogRequest struct {
	HostCallbackID string         `json:"host_callback_id,omitempty"`
	Level          string         `json:"level,omitempty"`
	Message        string         `json:"message,omitempty"`
	Fields         map[string]any `json:"fields,omitempty"`
}

type abiRegistration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  abiCapabilities    `json:"capabilities"`
}

type abiCapabilities struct {
	RequestInterceptor     bool `json:"request_interceptor"`
	ResponseInterceptor    bool `json:"response_interceptor"`
	StreamChunkInterceptor bool `json:"response_stream_interceptor"`
}

func buildJSHandlerRegistration(req abiLifecycleRequest) (*jsHandlerPlugin, abiRegistration, error) {
	plugin, errBuild := buildPlugin(req.ConfigYAML, req.PluginDir)
	if errBuild != nil {
		return nil, abiRegistration{}, errBuild
	}
	p, ok := plugin.Capabilities.RequestInterceptor.(*jsHandlerPlugin)
	if !ok || p == nil {
		return nil, abiRegistration{}, fmt.Errorf("jshandler plugin registration returned invalid interceptor")
	}
	return p, abiRegistration{
		SchemaVersion: jsHandlerSchemaVersion,
		Metadata:      plugin.Metadata,
		Capabilities: abiCapabilities{
			RequestInterceptor:     plugin.Capabilities.RequestInterceptor != nil,
			ResponseInterceptor:    plugin.Capabilities.ResponseInterceptor != nil,
			StreamChunkInterceptor: plugin.Capabilities.StreamChunkInterceptor != nil,
		},
	}, nil
}

func newHostLogRequest(hostCallbackID, message string) abiHostLogRequest {
	return abiHostLogRequest{
		HostCallbackID: hostCallbackID,
		Level:          "info",
		Message:        "JS console log: " + message,
		Fields: map[string]any{
			"plugin_id": pluginName,
		},
	}
}

func newJSConsoleLoggerWithFallback(write func(message string) error) jsConsoleLogger {
	return func(message string) error {
		if write == nil {
			return defaultJSConsoleLogger(message)
		}
		if errLog := write(message); errLog != nil {
			return defaultJSConsoleLogger(message)
		}
		return nil
	}
}
