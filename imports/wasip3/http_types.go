package wasip3

import (
	"sync"

	"github.com/samyfodil/wazy/component"
)

// The tags wasi:http's resources are minted under.
const (
	fieldsTag uint32 = iota + 2
	requestTag
	optionsTag
	responseTag
)

// The cases of wasi:http/types' variants this host makes.
const (
	errDNSError              uint32 = 1
	errDestinationNotFound   uint32 = 2
	errConnectionRefused     uint32 = 6
	errConnectionTimeout     uint32 = 8
	errHTTPRequestURIInvalid uint32 = 19
	errHTTPProtocolError     uint32 = 35
	errInternalError         uint32 = 38

	headerInvalidSyntax uint32 = 0
	headerForbidden     uint32 = 1
	headerImmutable     uint32 = 2

	optionsImmutable uint32 = 1

	methodOther uint32 = 9
	schemeOther uint32 = 2
)

var methods = []string{"GET", "HEAD", "POST", "PUT", "DELETE", "CONNECT", "OPTIONS", "TRACE", "PATCH"}

// httpTypes is wasi:http/types' signatures, built once: a TypeTable and the
// FuncDescs that index it.
type httpTypes struct {
	tbl *component.TypeTable

	str, bytes, u16, u64        component.TypeRef
	entries, values             component.TypeRef // list<tuple<string, list<u8>>>, list<list<u8>>
	headerError, optionsError   component.TypeRef
	method, scheme, errorCode   component.TypeRef
	fields, request, options    component.TypeRef // own
	response                    component.TypeRef
	bFields, bRequest, bOptions component.TypeRef // borrow
	bResponse                   component.TypeRef
	body                        component.TypeRef // stream<u8>
	outcome, outcomeFuture      component.TypeRef // result<_, error-code>, future of it
	trailers, trailersFuture    component.TypeRef // result<option<own<fields>>, error-code>, future of it
	ok                          component.TypeRef // result

	// The rest every signature needs, interned here so that the table is
	// complete -- and read-only -- before any instance uses it.
	u8, optStr, optScheme, optDur           component.TypeRef
	optOptions, optBody                     component.TypeRef
	headerResult, valuesResult, fieldsRes   component.TypeRef
	optionsResult, messageAndSent, consumed component.TypeRef
	requestAndSent, sendResult              component.TypeRef

	errorNames []string // error-code's cases
}

// errorName is code's case name, and its payload when it is a message.
func errorName(code component.VariantValue) string {
	names := httpTypesOnce().errorNames
	if int(code.Disc) >= len(names) {
		return "an unknown error-code"
	}
	if msg, ok := code.Payload.(string); ok {
		return names[code.Disc] + ": " + msg
	}
	return names[code.Disc]
}

var httpTypesOnce = sync.OnceValue(newHTTPTypes)

func newHTTPTypes() *httpTypes {
	t := component.NewTypeTable()
	h := &httpTypes{tbl: t, str: component.Prim("string"), u16: component.Prim("u16"), u64: component.Prim("u64")}
	h.bytes = t.List(component.Prim("u8"))
	h.entries = t.List(t.Tuple(h.str, h.bytes))
	h.values = t.List(h.bytes)
	optStr := t.Option(h.str)
	h.headerError = t.Variant(
		component.VariantCaseSpec{Name: "invalid-syntax"},
		component.VariantCaseSpec{Name: "forbidden"},
		component.VariantCaseSpec{Name: "immutable"},
		component.VariantCaseSpec{Name: "size-exceeded"},
		component.VariantCaseSpec{Name: "other", Type: optStr},
	)
	h.optionsError = t.Variant(
		component.VariantCaseSpec{Name: "not-supported"},
		component.VariantCaseSpec{Name: "immutable"},
		component.VariantCaseSpec{Name: "other", Type: optStr},
	)
	var mcases []component.VariantCaseSpec
	for _, m := range []string{"get", "head", "post", "put", "delete", "connect", "options", "trace", "patch"} {
		mcases = append(mcases, component.VariantCaseSpec{Name: m})
	}
	h.method = t.Variant(append(mcases, component.VariantCaseSpec{Name: "other", Type: h.str})...)
	h.scheme = t.Variant(
		component.VariantCaseSpec{Name: "HTTP"},
		component.VariantCaseSpec{Name: "HTTPS"},
		component.VariantCaseSpec{Name: "other", Type: h.str},
	)

	optU8, optU16, optU32, optU64 := t.Option(component.Prim("u8")), t.Option(h.u16), t.Option(component.Prim("u32")), t.Option(h.u64)
	dnsPayload := t.Record("rcode", optStr, "info-code", optU16)
	tlsPayload := t.Record("alert-id", optU8, "alert-message", optStr)
	sizePayload := t.Record("field-name", optStr, "field-size", optU32)
	c := func(name string, ty ...component.TypeRef) component.VariantCaseSpec {
		cs := component.VariantCaseSpec{Name: name}
		if len(ty) > 0 {
			cs.Type = ty[0]
		}
		return cs
	}
	errorCases := []component.VariantCaseSpec{
		c("DNS-timeout"), c("DNS-error", dnsPayload), c("destination-not-found"), c("destination-unavailable"),
		c("destination-IP-prohibited"), c("destination-IP-unroutable"), c("connection-refused"),
		c("connection-terminated"), c("connection-timeout"), c("connection-read-timeout"),
		c("connection-write-timeout"), c("connection-limit-reached"), c("TLS-protocol-error"),
		c("TLS-certificate-error"), c("TLS-alert-received", tlsPayload), c("HTTP-request-denied"),
		c("HTTP-request-length-required"), c("HTTP-request-body-size", optU64), c("HTTP-request-method-invalid"),
		c("HTTP-request-URI-invalid"), c("HTTP-request-URI-too-long"), c("HTTP-request-header-section-size", optU32),
		c("HTTP-request-header-size", t.Option(sizePayload)), c("HTTP-request-trailer-section-size", optU32),
		c("HTTP-request-trailer-size", sizePayload), c("HTTP-response-incomplete"),
		c("HTTP-response-header-section-size", optU32), c("HTTP-response-header-size", sizePayload),
		c("HTTP-response-body-size", optU64), c("HTTP-response-trailer-section-size", optU32),
		c("HTTP-response-trailer-size", sizePayload), c("HTTP-response-transfer-coding", optStr),
		c("HTTP-response-content-coding", optStr), c("HTTP-response-timeout"), c("HTTP-upgrade-failed"),
		c("HTTP-protocol-error"), c("loop-detected"), c("configuration-error"), c("internal-error", optStr),
	}
	h.errorCode = t.Variant(errorCases...)
	for _, cs := range errorCases {
		h.errorNames = append(h.errorNames, cs.Name)
	}

	h.fields, h.request, h.options, h.response = t.Own(fieldsTag), t.Own(requestTag), t.Own(optionsTag), t.Own(responseTag)
	h.bFields, h.bRequest, h.bOptions, h.bResponse = t.Borrow(fieldsTag), t.Borrow(requestTag), t.Borrow(optionsTag), t.Borrow(responseTag)
	h.body = t.Stream(component.Prim("u8"))
	h.outcome = t.Result(component.TypeRef{}, h.errorCode)
	h.outcomeFuture = t.Future(h.outcome)
	h.trailers = t.Result(t.Option(h.fields), h.errorCode)
	h.trailersFuture = t.Future(h.trailers)
	h.ok = t.Result(component.TypeRef{}, component.TypeRef{})

	h.u8, h.optStr, h.optScheme, h.optDur = component.Prim("u8"), optStr, t.Option(h.scheme), optU64
	h.optOptions, h.optBody = t.Option(h.options), t.Option(h.body)
	h.headerResult = t.Result(component.TypeRef{}, h.headerError)
	h.valuesResult = t.Result(h.values, h.headerError)
	h.fieldsRes = t.Result(h.fields, h.headerError)
	h.optionsResult = t.Result(component.TypeRef{}, h.optionsError)
	h.requestAndSent = t.Tuple(h.request, h.outcomeFuture)
	h.messageAndSent = t.Tuple(h.response, h.outcomeFuture)
	h.consumed = t.Tuple(h.body, h.trailersFuture)
	h.sendResult = t.Result(h.response, h.errorCode)
	return h
}

func (h *httpTypes) fn(params []component.TypeRef, result component.TypeRef) component.FuncDesc {
	return h.tbl.Func(params, result)
}

func refs(r ...component.TypeRef) []component.TypeRef { return r }

func variant(disc uint32, payload component.Value) component.VariantValue {
	return component.VariantValue{Disc: disc, Payload: payload}
}

func errResult(code component.VariantValue) component.ResultValue {
	return component.ResultValue{IsErr: true, Payload: code}
}

func internalError(msg string) component.VariantValue { return variant(errInternalError, msg) }
