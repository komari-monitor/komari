package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/komari-monitor/komari/database/models"
)

const RPC_VERSION = "2.0"

// Standard JSON-RPC 2.0 and Komari error codes.
const (
	ParseError     = -32700
	InvalidRequest = -32600
	MethodNotFound = -32601
	InvalidParams  = -32602
	InternalError  = -32603

	NotFound         = -32044
	AlreadyExists    = -32045
	PermissionDenied = -32041
	Unauthenticated  = -32040
	Cancelled        = -32010
	DeadlineExceeded = -32011
	Aborted          = -32021
	OutOfRange       = -32022
	Unimplemented    = -32050
	Unavailable      = -32051
	DataLoss         = -32052
)

type JsonRpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func MakeError(code int, msg string, data any) *JsonRpcError {
	return &JsonRpcError{Code: code, Message: msg, Data: data}
}

func (e *JsonRpcError) Error() string {
	return fmt.Sprintf("JSON-RPC Error %d: %s", e.Code, e.Message)
}

func (e *JsonRpcError) Response() *JsonRpcResponse { return e.ResponseWithID(nil) }

func (e *JsonRpcError) ResponseWithID(id any) *JsonRpcResponse {
	return &JsonRpcResponse{Version: RPC_VERSION, Error: e, ID: id}
}

type JsonRpcResponse struct {
	Version string        `json:"jsonrpc"`
	ID      any           `json:"id,omitempty"`
	Result  any           `json:"result,omitempty"`
	Error   *JsonRpcError `json:"error,omitempty"`
}

func SuccessResponse(id, result any) *JsonRpcResponse {
	return &JsonRpcResponse{Version: RPC_VERSION, ID: id, Result: result}
}

func ErrorResponse(id any, code int, msg string, data any) *JsonRpcResponse {
	return &JsonRpcResponse{Version: RPC_VERSION, ID: id, Error: &JsonRpcError{Code: code, Message: msg, Data: data}}
}

type JsonRpcRequest struct {
	Version string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
	ID      any    `json:"id,omitempty"`
}

func NewRequest(id any, method string, params any) *JsonRpcRequest {
	return &JsonRpcRequest{Version: RPC_VERSION, Method: method, Params: params, ID: id}
}

func (r *JsonRpcRequest) Validate() *JsonRpcError {
	if r == nil {
		return &JsonRpcError{Code: InvalidRequest, Message: "invalid request: null"}
	}
	if r.Version != RPC_VERSION {
		return &JsonRpcError{Code: InvalidRequest, Message: "invalid jsonrpc version"}
	}
	if strings.TrimSpace(r.Method) == "" {
		return &JsonRpcError{Code: InvalidRequest, Message: "method required"}
	}
	return nil
}

// ParseRequests parses a single JSON-RPC request object or a non-empty batch array.
func ParseRequests(data []byte) ([]*JsonRpcRequest, *JsonRpcError) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, &JsonRpcError{Code: ParseError, Message: "empty body"}
	}
	switch data[0] {
	case '{':
		var r JsonRpcRequest
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, &JsonRpcError{Code: ParseError, Message: "invalid json", Data: err.Error()}
		}
		if e := r.Validate(); e != nil {
			return nil, e
		}
		return []*JsonRpcRequest{&r}, nil
	case '[':
		var arr []JsonRpcRequest
		if err := json.Unmarshal(data, &arr); err != nil {
			return nil, &JsonRpcError{Code: ParseError, Message: "invalid json", Data: err.Error()}
		}
		if len(arr) == 0 {
			return nil, &JsonRpcError{Code: InvalidRequest, Message: "empty batch"}
		}
		res := make([]*JsonRpcRequest, 0, len(arr))
		for i := range arr {
			rr := arr[i]
			if e := rr.Validate(); e != nil {
				return nil, e
			}
			res = append(res, &rr)
		}
		return res, nil
	default:
		return nil, &JsonRpcError{Code: ParseError, Message: "invalid json: not object/array"}
	}
}

// GetParamAs reads a named parameter from an object Params map and converts it to T.
func GetParamAs[T any](req *JsonRpcRequest, name string) (val T, ok bool) {
	if req == nil || req.Params == nil {
		return
	}
	m, isMap := req.Params.(map[string]any)
	if !isMap {
		return
	}
	raw, exists := m[name]
	if !exists {
		return
	}
	if v, good := raw.(T); good {
		return v, true
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return
	}
	var t T
	if err = json.Unmarshal(b, &t); err != nil {
		return
	}
	return t, true
}

// BindParams binds Params (named object, positional array, or single scalar) into target.
func (r *JsonRpcRequest) BindParams(target any) error {
	if r == nil {
		return errors.New("nil request")
	}
	if target == nil || reflect.ValueOf(target).Kind() != reflect.Ptr {
		return errors.New("target must be pointer")
	}
	if r.Params == nil {
		return nil
	}
	switch p := r.Params.(type) {
	case map[string]any:
		return remarshalInto(p, target)
	case []any:
		rv := reflect.ValueOf(target).Elem()
		if rv.Kind() != reflect.Struct {
			return remarshalInto(p, target)
		}
		rt := rv.Type()
		ai := 0
		for i := 0; i < rt.NumField() && ai < len(p); i++ {
			if rt.Field(i).PkgPath != "" {
				continue
			}
			if err := assignField(rv.Field(i), p[ai]); err != nil {
				return err
			}
			ai++
		}
		return nil
	default:
		rv := reflect.ValueOf(target).Elem()
		if rv.Kind() != reflect.Struct {
			return remarshalInto(p, target)
		}
		rt := rv.Type()
		for i := 0; i < rt.NumField(); i++ {
			if rt.Field(i).PkgPath != "" {
				continue
			}
			return assignField(rv.Field(i), p)
		}
		return nil
	}
}

func assignField(fv reflect.Value, raw any) error {
	if raw != nil {
		val := reflect.ValueOf(raw)
		if val.IsValid() {
			if val.Type().AssignableTo(fv.Type()) {
				fv.Set(val)
				return nil
			}
			if val.Type().ConvertibleTo(fv.Type()) {
				fv.Set(val.Convert(fv.Type()))
				return nil
			}
		}
	}
	tmp := reflect.New(fv.Type())
	if err := remarshalInto(raw, tmp.Interface()); err != nil {
		return err
	}
	fv.Set(tmp.Elem())
	return nil
}

func remarshalInto(src, target any) error {
	b, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, target)
}

// ContextMeta carries caller authentication and transport metadata into RPC handlers.
type ContextMeta struct {
	Principal      *Principal
	Permission     string
	User           *models.User
	UserUUID       string
	ClientToken    string
	ClientUUID     string
	SessionToken   string
	RemoteIP       string
	UserAgent      string
	RequestOrigin  string
	TempShareValid bool
}

type ctxMetaKey struct{}

func NewContextWithMeta(parent context.Context, meta *ContextMeta) context.Context {
	if parent == nil {
		parent = context.Background()
	}
	if meta == nil {
		return parent
	}
	return context.WithValue(parent, ctxMetaKey{}, meta)
}

func MetaFromContext(ctx context.Context) *ContextMeta {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(ctxMetaKey{}).(*ContextMeta)
	return m
}
