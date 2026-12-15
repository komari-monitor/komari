package rpc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Handler handles one JSON-RPC method call.
type Handler func(ctx context.Context, req *JsonRpcRequest) (any, *JsonRpcError)

type ParamMeta struct {
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Description string `json:"description,omitempty"`
}

type MethodMeta struct {
	Name             string      `json:"name"`
	Summary          string      `json:"summary,omitempty"`
	Description      string      `json:"description,omitempty"`
	Params           []ParamMeta `json:"params,omitempty"`
	AdditionalParams bool        `json:"additional_params,omitempty"`
	Returns          string      `json:"returns,omitempty"`
	Example          any         `json:"example,omitempty"`
}

// RegisteredMethod describes a non-internal registered RPC method and its
// associated metadata and scope configuration.
type RegisteredMethod struct {
	Method          string
	Meta            MethodMeta
	HasScope        bool
	Scope           string
	UserSessionOnly bool
}

type methodEntry struct {
	handler         Handler
	meta            *MethodMeta
	scope           string
	hasScope        bool
	sensitive       bool
	userSessionOnly bool
}

var (
	regMu    sync.RWMutex
	registry = map[string]*methodEntry{}
)

func entryLocked(method string) *methodEntry {
	e := registry[method]
	if e == nil {
		e = &methodEntry{}
		registry[method] = e
	}
	return e
}

// Register registers a method handler; prefix "rpc." is reserved for internal methods.
func Register(method string, h Handler) error {
	method = strings.TrimSpace(method)
	if method == "" {
		return errors.New("method empty")
	}
	if strings.HasPrefix(method, "rpc.") {
		return errors.New("method prefix 'rpc.' is reserved")
	}
	regMu.Lock()
	defer regMu.Unlock()
	e := entryLocked(method)
	if e.handler != nil {
		return fmt.Errorf("method already registered: %s", method)
	}
	e.handler = h
	if e.meta == nil {
		e.meta = &MethodMeta{Name: method}
	}
	return nil
}

func MustRegister(method string, h Handler) {
	if err := Register(method, h); err != nil {
		panic(err)
	}
}

func RegisterMeta(name string, meta *MethodMeta) {
	if name == "" || meta == nil {
		return
	}
	if meta.Name == "" {
		meta.Name = name
	}
	regMu.Lock()
	entryLocked(name).meta = meta
	regMu.Unlock()
}

func RegisterWithMeta(method string, h Handler, meta *MethodMeta) error {
	if err := Register(method, h); err != nil {
		return err
	}
	if meta != nil {
		RegisterMeta(method, meta)
	}
	return nil
}

// Unregister removes a registered handler and its metadata (for plugin unload).
func Unregister(method string) bool {
	method = strings.TrimSpace(method)
	if method == "" || strings.HasPrefix(method, "rpc.") {
		return false
	}
	regMu.Lock()
	defer regMu.Unlock()
	e := registry[method]
	if e == nil || e.handler == nil {
		return false
	}
	e.handler = nil
	e.meta = nil
	if !e.hasScope && !e.sensitive && !e.userSessionOnly {
		delete(registry, method)
	}
	return true
}

func ListMethods() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	res := make([]string, 0, len(registry))
	for k, e := range registry {
		if e.handler != nil {
			res = append(res, k)
		}
	}
	return res
}

func RegisterMethodScope(method, scope string) {
	regMu.Lock()
	e := entryLocked(method)
	e.scope = scope
	e.hasScope = true
	regMu.Unlock()
}

// RequiredScope returns the required API key scope for an admin RPC method.
// Unregistered methods fail closed to ScopeFullAdmin ("*").
func RequiredScope(method string) string {
	regMu.RLock()
	defer regMu.RUnlock()
	e := registry[method]
	if e == nil || !e.hasScope || e.scope == "" {
		return ScopeFullAdmin
	}
	return e.scope
}

func HasExplicitMethodScope(method string) bool {
	regMu.RLock()
	defer regMu.RUnlock()
	e := registry[method]
	return e != nil && e.hasScope
}

// RegisterUserSessionOnly restricts the given methods to interactive user
// sessions only, denying all API keys (including ScopeFullAdmin "*").
func RegisterUserSessionOnly(methods ...string) {
	regMu.Lock()
	for _, method := range methods {
		entryLocked(method).userSessionOnly = true
	}
	regMu.Unlock()
}

// IsUserSessionOnly reports whether method may only be invoked by an
// interactive user session (PrincipalUser).
func IsUserSessionOnly(method string) bool {
	regMu.RLock()
	defer regMu.RUnlock()
	e := registry[method]
	return e != nil && e.userSessionOnly
}

func MarkSensitive(method string) {
	regMu.Lock()
	entryLocked(method).sensitive = true
	regMu.Unlock()
}

func IsSensitive(method string) bool {
	regMu.RLock()
	defer regMu.RUnlock()
	e := registry[method]
	return e != nil && e.sensitive
}

func Invoke(method string, params any) (any, *JsonRpcError) {
	req := &JsonRpcRequest{Version: RPC_VERSION, Method: method, Params: params}
	if e := req.Validate(); e != nil {
		return nil, e
	}
	h := lookupHandler(method)
	if h == nil {
		return nil, &JsonRpcError{Code: MethodNotFound, Message: "method not found", Data: method}
	}
	return h(context.Background(), req)
}

func Call(id any, method string, params any) *JsonRpcResponse {
	return CallWithContext(context.Background(), id, method, params)
}

func CallWithContext(ctx context.Context, id any, method string, params any) *JsonRpcResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	req := &JsonRpcRequest{Version: RPC_VERSION, Method: method, Params: params, ID: id}
	if e := req.Validate(); e != nil {
		return ErrorResponse(id, e.Code, e.Message, e.Data)
	}
	h := lookupHandler(method)
	if h == nil {
		return ErrorResponse(id, MethodNotFound, "method not found", method)
	}
	result, jerr := h(ctx, req)
	if jerr != nil {
		return ErrorResponse(id, jerr.Code, jerr.Message, jerr.Data)
	}
	return SuccessResponse(id, result)
}

func lookupHandler(method string) Handler {
	regMu.RLock()
	defer regMu.RUnlock()
	if e := registry[method]; e != nil {
		return e.handler
	}
	return nil
}

func registerInternal(method string, h Handler, meta *MethodMeta) {
	if !strings.HasPrefix(method, "rpc.") {
		method = "rpc." + method
	}
	if meta == nil {
		meta = &MethodMeta{Name: method}
	} else if meta.Name == "" {
		meta.Name = method
	}
	regMu.Lock()
	e := entryLocked(method)
	if e.handler == nil {
		e.handler = h
	}
	e.meta = meta
	regMu.Unlock()
}

func listMetas(includeInternal bool) []*MethodMeta {
	regMu.RLock()
	out := make([]*MethodMeta, 0, len(registry))
	for name, e := range registry {
		if e.handler == nil || (!includeInternal && strings.HasPrefix(name, "rpc.")) {
			continue
		}
		if e.meta != nil {
			out = append(out, &MethodMeta{Name: e.meta.Name, Summary: e.meta.Summary})
		} else {
			out = append(out, &MethodMeta{Name: name})
		}
	}
	regMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ListRegisteredMethods returns a sorted snapshot of all non-internal registered
// methods with full copied metadata and scope declarations.
func ListRegisteredMethods() []RegisteredMethod {
	regMu.RLock()
	out := make([]RegisteredMethod, 0, len(registry))
	for name, e := range registry {
		if e.handler == nil || strings.HasPrefix(name, "rpc.") {
			continue
		}
		meta := MethodMeta{Name: name}
		if e.meta != nil {
			meta = *e.meta
			if meta.Name == "" {
				meta.Name = name
			}
			if len(e.meta.Params) > 0 {
				meta.Params = append([]ParamMeta(nil), e.meta.Params...)
			}
		}
		out = append(out, RegisteredMethod{
			Method:          name,
			Meta:            meta,
			HasScope:        e.hasScope,
			Scope:           e.scope,
			UserSessionOnly: e.userSessionOnly,
		})
	}
	regMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Method < out[j].Method })
	return out
}

func init() {
	registerInternal("rpc.methods", func(_ context.Context, req *JsonRpcRequest) (any, *JsonRpcError) {
		var params struct {
			ShowInternal bool `json:"internal"`
		}
		req.BindParams(&params)
		all := ListMethods()
		out := make([]string, 0, len(all))
		for _, m := range all {
			if params.ShowInternal || !strings.HasPrefix(m, "rpc.") {
				out = append(out, m)
			}
		}
		sort.Strings(out)
		return out, nil
	}, &MethodMeta{
		Name:        "rpc.methods",
		Summary:     "List methods",
		Description: "Return the list of currently callable methods. By default, internal methods are not included. Pass internal=true to include them.",
		Params:      []ParamMeta{{Name: "internal", Type: "bool", Description: "Whether to include internal rpc.* methods"}},
		Returns:     "[]string",
	})
	registerInternal("rpc.version", func(_ context.Context, _ *JsonRpcRequest) (any, *JsonRpcError) {
		return RPC_VERSION, nil
	}, &MethodMeta{Name: "rpc.version", Summary: "Return the RPC version", Returns: "string"})
	registerInternal("rpc.ping", func(_ context.Context, _ *JsonRpcRequest) (any, *JsonRpcError) {
		return "pong", nil
	}, &MethodMeta{Name: "rpc.ping", Summary: "Health check, returns pong", Returns: "string"})
	registerInternal("rpc.help", func(_ context.Context, req *JsonRpcRequest) (any, *JsonRpcError) {
		var params struct {
			Method string `json:"method"`
		}
		req.BindParams(&params)
		if params.Method != "" {
			regMu.RLock()
			e := registry[params.Method]
			var meta *MethodMeta
			if e != nil && e.handler != nil {
				meta = e.meta
			}
			regMu.RUnlock()
			if meta == nil {
				return nil, MakeError(InvalidRequest, "method not found", nil)
			}
			return meta, nil
		}
		return listMetas(true), nil
	}, &MethodMeta{
		Name:        "rpc.help",
		Summary:     "Get method help",
		Description: "Returns detailed metadata for the specified method if given.",
		Params:      []ParamMeta{{Name: "method", Type: "string", Description: "Target method name (mutually exclusive with list)"}},
		Returns:     "MethodMeta",
	})
}
