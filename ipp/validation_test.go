package ipp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

const address = "0x1111111111111111111111111111111111111111"
const protocolAddress = "0x3333333333333333333333333333333333333333"
const origin = "https://connect.invisipay.fi"
const hash = "0x0101010101010101010101010101010101010101010101010101010101010101"

func sessionJSON() []byte {
	return []byte(`{"ippVersion":1,"type":"payment_session","mode":"payment","sessionId":"ses_test","status":"open","merchant":{"name":"Store"},"options":[{"id":"base_usdc","method":"invisi","network":"eip155:8453","asset":{"address":"` + address + `","symbol":"USDC","decimals":6},"amount":"10000000"}],"activeRequestId":null,"createdAt":"2026-11-17T08:00:00Z","expiresAt":"2026-11-17T08:05:00Z","links":{"confirm":{"href":"` + origin + `/custom/confirm","method":"POST"},"request":null},"failureReason":null,"receipt":null,"evidenceStatus":null,"exceptionSummary":{"count":0,"unresolvedCount":0}}`)
}
func requestJSON() []byte {
	return []byte(`{"ippVersion":1,"type":"payment_request","mode":"payment","method":"invisi","sessionId":"ses_test","requestId":"req_test","optionId":"base_usdc","status":"requires_action","payment":{"network":"eip155:8453","protocolAddress":"` + protocolAddress + `","tokenAddress":"` + address + `","amount":"10000000","recipient":{"type":"identity","identity":"` + hash + `"}},"createdAt":"2026-11-17T08:02:00Z","expiresAt":"2026-11-17T08:20:00Z","links":{"credentials":{"href":"` + origin + `/custom/hints","method":"POST"}},"failureReason":null}`)
}
func TestValidationAndIndependentWindows(t *testing.T) {
	s, e := ParsePaymentSession(sessionJSON(), origin)
	if e != nil {
		t.Fatal(e)
	}
	r, e := ParsePaymentRequest(requestJSON(), origin)
	if e != nil {
		t.Fatal(e)
	}
	if e = AssertRequestMatchesSession(r, s); e != nil {
		t.Fatal(e)
	}
	r.Payment.Amount = "2"
	if AssertRequestMatchesSession(r, s) == nil {
		t.Fatal("mismatched amount accepted")
	}
}
func TestSessionMerchantLogo(t *testing.T) {
	v, err := DecodeJSON(sessionJSON())
	if err != nil {
		t.Fatal(err)
	}
	merchant := v.(map[string]any)["merchant"].(map[string]any)
	const logo = "https://xn--bcher-kva.example/store.png"
	merchant["logoUrl"] = logo
	merchant["logourl"] = "https://other.example/alias.png"
	s, err := ParsePaymentSession(encoded(t, v), origin)
	if err != nil || s.Merchant.LogoURL == nil || *s.Merchant.LogoURL != logo {
		t.Fatalf("cross-origin logo lost: %v", err)
	}
	for _, bad := range []any{
		nil, "", 42, map[string]any{}, "/logo.png", "http://cdn.example/store.png",
		"https://user:pass@cdn.example/store.png", "https://:8080/logo", "https://cdn.example/%ZZ",
		"https://0x/logo.png", "https://cdn.0x/logo.png", "https://cdn%25.example/logo.png",
		logo + "?v=1", logo + "#icon", logo + "?", logo + "#",
	} {
		merchant["logoUrl"] = bad
		got, err := ParsePaymentSession(encoded(t, v), origin)
		if err != nil || got.Merchant.LogoURL != nil || bytes.Contains(encoded(t, got), []byte(`"logoUrl"`)) {
			t.Errorf("invalid logo was not dropped: %v, %v", bad, err)
		}
	}
	delete(merchant, "name")
	if _, err := ParsePaymentSession(encoded(t, v), origin); err == nil {
		t.Fatal("accepted merchant without a name")
	}
}

func TestStrictMessages(t *testing.T) {
	tests := []string{
		strings.Replace(string(sessionJSON()), `"ippVersion":1`, `"ippVersion":1,"ippVersion":1`, 1),
		strings.Replace(string(sessionJSON()), `"ippVersion":1`, `"ippVersion":1.5`, 1),
		strings.Replace(string(sessionJSON()), `"ippVersion":1`, `"ippVersion":2.0`, 1),
		strings.Replace(string(sessionJSON()), `"count":0`, `"count":-1`, 1),
		strings.Replace(string(sessionJSON()), `"name":"Store"`, `"name":"\ud800"`, 1),
		strings.Replace(string(sessionJSON()), `"sessionId":`, `"sessionid":`, 1),
		strings.Replace(string(sessionJSON()), `"name":`, `"unknown":{"x":1,"\u0078":2},"name":`, 1),
		strings.Replace(string(sessionJSON()), `"name":`, `"unknown":"\ud800","name":`, 1),
		strings.Replace(string(sessionJSON()), `"name":`, `"unknown":1e999,"name":`, 1),
		strings.Replace(string(sessionJSON()), `"name":`, `"unknown":`+strings.Repeat("[", 65)+strings.Repeat("]", 65)+`,"name":`, 1),
		strings.Replace(string(sessionJSON()), `"name":`, `"unknown":"`+strings.Repeat("a", MaxResponseBytes)+`","name":`, 1),
		strings.Replace(string(sessionJSON()), `"amount":"10000000"`, `"amount":"01"`, 1),
		strings.Replace(string(sessionJSON()), `"decimals":6`, `"decimals":256`, 1),
		strings.Replace(string(sessionJSON()), `"activeRequestId":null,`, "", 1),
		strings.Replace(string(sessionJSON()), `https://connect.invisipay.fi/custom/confirm`, `https://evil.test/custom/confirm`, 1),
	}
	for i, data := range tests {
		if _, e := ParsePaymentSession([]byte(data), origin); e == nil {
			t.Errorf("accepted invalid case %d", i)
		}
	}
}

func extendedJSON(t *testing.T, value, extension any) []byte {
	t.Helper()
	raw, err := DecodeJSON(encoded(t, value))
	if err != nil {
		t.Fatal(err)
	}
	var extend func(any)
	extend = func(v any) {
		switch obj := v.(type) {
		case []any:
			for _, item := range obj {
				extend(item)
			}
		case map[string]any:
			for _, child := range obj {
				extend(child)
			}
			obj["unknown"] = extension
		}
	}
	extend(raw)
	return encoded(t, raw)
}

func TestResponseExtensions(t *testing.T) {
	extra := []any{true, nil, map[string]any{"x": 1}}
	payment := confirmedPaymentSession(t)
	pay, err := ParsePaymentRequest(requestJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	credit, grant := creditMessages(t)
	credit.Options[0].Credit.InitialPayment = &InitialPaymentTerms{Amount: "5"}
	grant.Credit.InitialPayment = &InitialPaymentTerms{Amount: "5"}
	credit.Status, credit.EvidenceStatus = payment.Status, payment.EvidenceStatus
	credit.ActiveRequestID, credit.Links.Request = &grant.RequestID, payment.Links.Request
	credit.Receipt = new(Receipt)
	if err := json.Unmarshal(encoded(t, initialReceiptMap()), credit.Receipt); err != nil {
		t.Fatal(err)
	}
	for _, session := range []*PaymentSession{payment, credit} {
		got, err := ParsePaymentSession(extendedJSON(t, session, extra), origin)
		if err != nil || !bytes.Equal(encoded(t, got), encoded(t, session)) {
			t.Fatalf("%s session with extensions: %v", session.Mode, err)
		}
	}
	for _, request := range []*Request{pay, grant} {
		got, err := ParsePaymentRequest(extendedJSON(t, request, extra), origin)
		if err != nil || !bytes.Equal(encoded(t, got), encoded(t, request)) {
			t.Fatalf("%s request with extensions: %v", request.Mode, err)
		}
	}
}

func TestResponseRejectsConflictingFieldsEvenWhenNull(t *testing.T) {
	payment := string(encoded(t, confirmedPaymentSession(t)))
	credit, _ := creditMessages(t)
	for _, raw := range []string{
		strings.Replace(payment, `"amount":`, `"credit":null,"amount":`, 1),
		strings.Replace(string(encoded(t, credit)), `"credit":`, `"amount":null,"credit":`, 1),
		strings.Replace(payment, `"receipt":{`, `"receipt":{"initialPayment":null,`, 1),
		strings.Replace(payment, `"receipt":{`, `"receipt":{"creditId":null,`, 1),
	} {
		if _, err := ParsePaymentSession([]byte(raw), origin); err == nil {
			t.Error("accepted conflicting session fields")
		}
	}
	for _, field := range []string{"credit", "action"} {
		raw := strings.Replace(string(requestJSON()), `"payment":`, `"`+field+`":null,"payment":`, 1)
		if _, err := ParsePaymentRequest([]byte(raw), origin); err == nil {
			t.Errorf("accepted null %s in payment request", field)
		}
	}
}

func TestResponseUsesExactFieldNames(t *testing.T) {
	raw := strings.NewReplacer(
		`"sessionId":`, `"sessionid":"other","returnurl":"https://other.test/","sessionId":`,
		`"unresolvedCount":`, `"unresolvedcount":1,"unresolvedCount":`,
	).Replace(string(sessionJSON()))
	got, err := ParsePaymentSession([]byte(raw), origin)
	if err != nil || got.SessionID != "ses_test" || got.ReturnURL != nil || got.ExceptionSummary.UnresolvedCount != 0 {
		t.Fatalf("session fields changed: %v", err)
	}
	raw = strings.Replace(string(requestJSON()), `"tokenAddress":`, `"tokenaddress":"other","tokenAddress":`, 1)
	request, err := ParsePaymentRequest([]byte(raw), origin)
	if err != nil || request.Payment.TokenAddress != address {
		t.Fatalf("token address changed: %v", err)
	}
}

func TestInputRejectsExtensions(t *testing.T) {
	credit, _ := creditMessages(t)
	credit.Options[0].Credit.InitialPayment = &InitialPaymentTerms{Amount: "5"}
	input := CheckoutInput{IPPVersion: 1, Mode: Credit, Options: credit.Options, ExpiresAt: credit.ExpiresAt}
	raw := string(encoded(t, input))
	if _, err := ParseCheckoutInput([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"ippVersion", "id", "symbol", "spender", "amount"} {
		key := `"` + field + `":`
		extra := strings.Replace(raw, key, `"extra":null,`+key, 1)
		if _, err := ParseCheckoutInput([]byte(extra)); err == nil {
			t.Errorf("accepted checkout extension next to %s", field)
		}
	}
	credential := Credential{IPPVersion: 1, Type: "credential", Mode: Payment, Method: "invisi", SessionID: "ses_test", RequestID: "req_test", Proof: Proof{Type: "note", TransactionHash: hash, Commitment: hash}}
	raw = string(encoded(t, credential))
	if _, err := ParseCredential([]byte(raw), nil); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"ippVersion":`, `"commitment":`} {
		extra := strings.Replace(raw, key, `"extra":null,`+key, 1)
		if _, err := ParseCredential([]byte(extra), nil); err == nil {
			t.Errorf("accepted credential extension next to %s", key)
		}
	}
}

func TestProvisionalSessionValidation(t *testing.T) {
	payment := confirmedPaymentSession(t)
	payment.EvidenceStatus = new("provisional")
	got, err := ParsePaymentSession(encoded(t, payment), origin)
	if err != nil || got.EvidenceStatus == nil || *got.EvidenceStatus != "provisional" {
		t.Fatalf("expected provisional payment session, got %v, %v", got, err)
	}

	credit, _ := creditMessages(t)
	credit.ActiveRequestID = payment.ActiveRequestID
	credit.Links.Request = payment.Links.Request
	credit.Status = "succeeded"
	credit.EvidenceStatus = new("provisional")
	credit.Receipt = new(Receipt)
	if err := json.Unmarshal(encoded(t, initialReceiptMap()), credit.Receipt); err != nil {
		t.Fatal(err)
	}
	if got, err := ParsePaymentSession(encoded(t, credit), origin); err != nil || got.EvidenceStatus == nil || *got.EvidenceStatus != "provisional" {
		t.Fatalf("expected provisional credit session, got %v, %v", got, err)
	}

	for _, test := range []struct {
		name   string
		source *PaymentSession
		change func(*PaymentSession)
	}{
		{"missing receipt", payment, func(s *PaymentSession) { s.Receipt = nil }},
		{"invalid receipt", payment, func(s *PaymentSession) { s.Receipt.BlockHash = "invalid" }},
		{"pending status", payment, func(s *PaymentSession) { s.Status, s.Receipt = "processing", nil }},
		{"missing evidence", payment, func(s *PaymentSession) { s.EvidenceStatus = nil }},
		{"unknown evidence", payment, func(s *PaymentSession) { s.EvidenceStatus = new("unknown") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := clone(test.source)
			test.change(session)
			if _, err := ParsePaymentSession(encoded(t, session), origin); err == nil {
				t.Fatal("accepted invalid session")
			}
		})
	}
}

func TestDescriptionValidation(t *testing.T) {
	const description = "A report"
	session := sessionJSON()
	parsed, err := ParsePaymentSession(session, origin)
	if err != nil || parsed.Description != nil {
		t.Fatalf("omitted session description: %v", err)
	}
	input, err := json.Marshal(CheckoutInput{IPPVersion: 1, Mode: Payment, Options: parsed.Options, ExpiresAt: parsed.ExpiresAt})
	if err != nil {
		t.Fatal(err)
	}
	if parsed, err := ParseCheckoutInput(input); err != nil || parsed.Description != nil {
		t.Fatalf("omitted checkout description: %v", err)
	}
	for _, test := range []struct {
		name      string
		value     any
		sessionOK bool
		inputOK   bool
	}{
		{"null", nil, true, false},
		{"nonempty string", description, true, true},
		{"empty string", "", false, false},
		{"number", 1, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			value, err := json.Marshal(test.value)
			if err != nil {
				t.Fatal(err)
			}
			field := `{"description":` + string(value) + ","
			gotSession, sessionErr := ParsePaymentSession([]byte(field+string(session[1:])), origin)
			gotInput, inputErr := ParseCheckoutInput([]byte(field + string(input[1:])))
			if (sessionErr == nil) != test.sessionOK || (inputErr == nil) != test.inputOK {
				t.Fatalf("unexpected validation: session %v, checkout %v", sessionErr, inputErr)
			}
			if test.value == nil && gotSession.Description != nil {
				t.Fatal("null session description was not normalized")
			}
			if test.inputOK && (gotSession.Description == nil || *gotSession.Description != description || gotInput.Description == nil || *gotInput.Description != description) {
				t.Fatal("description was not preserved")
			}
		})
	}
}

func TestReturnURLValidation(t *testing.T) {
	session, err := ParsePaymentSession(sessionJSON(), origin)
	if err != nil || session.ReturnURL != nil {
		t.Fatalf("omitted returnUrl: %v", err)
	}
	input, err := json.Marshal(CheckoutInput{IPPVersion: 1, Mode: Payment, Options: session.Options, ExpiresAt: session.ExpiresAt})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ParseCheckoutInput(input); err != nil || got.ReturnURL != nil {
		t.Fatalf("omitted checkout returnUrl: %v", err)
	}
	const base = "http://merchant.example/"
	limit := base + strings.Repeat("é", (2048-len(base))/2)
	for _, test := range []struct {
		name string
		url  any
		ok   bool
	}{
		{"HTTP with query and fragment", base + "orders/1?from=checkout#status", true},
		{"custom scheme", "merchant-app://orders/1", true},
		{"2048 UTF-8 bytes", limit, true},
		{"2049 UTF-8 bytes", limit + "a", false},
		{"null", nil, false},
		{"empty", "", false},
		{"relative", "/orders/1", false},
		{"bare scheme", "merchant-app:", false},
		{"missing HTTP host", "http:///orders/1", false},
		{"maximum port", "http://merchant.example:65535/orders/1", true},
		{"out-of-range port", "http://merchant.example:65536/orders/1", false},
		{"invalid IP literal", "http://[invalid]/orders/1", false},
		{"IPv4", "http://127.0.0.1/orders/1", true},
		{"IPv6", "http://[2001:0db8::1]/orders/1", true},
		{"out-of-range IPv4", "http://127.0.0.999/orders/1", false},
		{"IPv4 shorthand", "http://127.1/orders/1", false},
		{"scoped IPv6", "https://[fe80::1%25en0]/orders/1", false},
		{"escaped host", "https://%65xample.com/orders/1", false},
		{"Unicode whitespace", base + "orders/\u00a01", false},
		{"malformed escape", base + "orders/1?value=%zz", false},
		{"valid escaped byte", base + "orders/%FF", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			value, err := json.Marshal(test.url)
			if err != nil {
				t.Fatal(err)
			}
			field := `{"returnUrl":` + string(value) + `,`
			gotInput, inputErr := ParseCheckoutInput([]byte(field + string(input[1:])))
			gotSession, sessionErr := ParsePaymentSession([]byte(field+string(sessionJSON()[1:])), origin)
			if (inputErr == nil) != test.ok || (sessionErr == nil) != test.ok {
				t.Fatalf("unexpected validation: checkout %v, session %v", inputErr, sessionErr)
			}
			if test.ok && (gotInput.ReturnURL == nil || gotSession.ReturnURL == nil || *gotInput.ReturnURL != test.url || *gotSession.ReturnURL != test.url) {
				t.Fatal("returnUrl was not preserved")
			}
		})
	}
}

func TestCheckoutAndUnsafeURLs(t *testing.T) {
	u, e := CreateCheckoutURL(origin+"/custom/session?route=one", "EXAMPLE_SESSION_TOKEN", "https://dapp.invisipay.fi/checkout")
	if e != nil {
		t.Fatal(e)
	}
	entry, e := ParseCheckoutEntry(u)
	if e != nil || entry.Token != "EXAMPLE_SESSION_TOKEN" {
		t.Fatal(e)
	}
	for _, u := range []string{"http://x.test/", "https://X.test/", "https://x.test", "https://x.test:443/", "https://x.test/a/../b", "https://x.test/?api_key=x", "https://x.test/#token=x", "https://x.test/%zz", "https://u@x.test/"} {
		if ValidateAPIURL(u, "") == nil {
			t.Error("accepted", u)
		}
	}
	c := Checkout{IPPVersion: 1, Type: "checkout", SessionURL: entry.SessionURL, CheckoutURL: u, ExpiresAt: "2026-11-17T08:05:00Z"}
	b, _ := json.Marshal(c)
	if _, e = ParseCheckout(b); e != nil {
		t.Fatal(e)
	}
	extended := strings.Replace(string(b), `"sessionUrl":`, `"extra":{},"sessionurl":"other","sessionUrl":`, 1)
	if got, err := ParseCheckout([]byte(extended)); err != nil || *got != c {
		t.Fatalf("checkout with extensions: %v", err)
	}
}

func TestURLCanonicalHostAndEscapes(t *testing.T) {
	for _, u := range []string{"https://[0:0:0:0:0:0:0:1]/a", "https://127.1/a", "https://x.test/?v='", "https://x.test/%ff", "https://x.test:/a"} {
		if ValidateAPIURL(u, "") == nil {
			t.Error("noncanonical URL accepted", u)
		}
	}
	for _, u := range []string{"https://[::1]/a", "https://127.0.0.1/a", "https://x.test:0/a", "https://x.test/?route=a;b"} {
		if ValidateAPIURL(u, "") != nil {
			t.Error("canonical URL rejected", u)
		}
	}
}

func TestTypedInputDoesNotRepairInvalidUnicode(t *testing.T) {
	s, _ := ParsePaymentSession(sessionJSON(), origin)
	bad := string([]byte{255})
	input := CheckoutInput{IPPVersion: 1, Mode: Payment, Options: s.Options, ExpiresAt: s.ExpiresAt, Description: &bad}
	if _, e := EncodeJSON(input); e == nil {
		t.Fatal("invalid UTF8 silently replaced")
	}
	r, _ := ParsePaymentRequest(requestJSON(), origin)
	r.SessionID = bad
	if _, e := EncodeJSON(r); e == nil {
		t.Fatal("invalid request identity repaired")
	}
}

func TestRequestRejectsLegacyAction(t *testing.T) {
	raw := strings.Replace(string(requestJSON()), `"createdAt":`, `"action":{"type":"invisi_transaction"},"createdAt":`, 1)
	if _, err := ParsePaymentRequest([]byte(raw), ""); err == nil {
		t.Fatal("legacy action accepted")
	}
}

func TestRequestWithoutAction(t *testing.T) {
	if _, err := ParsePaymentRequest(requestJSON(), ""); err != nil {
		t.Fatal(err)
	}
}
