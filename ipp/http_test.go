package ipp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(code int, b []byte) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}
}
func TestSessionHTTPAndRecovery(t *testing.T) {
	n := 0
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		n++
		if r.Header.Get("Authorization") != "Bearer SESSION_TOKEN" || r.Header.Get("Cookie") != "" {
			t.Fatal("wrong authorization")
		}
		switch n {
		case 1:
			if r.Method != "GET" {
				t.Fatal(r.Method)
			}
			return response(200, sessionJSON()), nil
		case 2:
			if r.Method != "POST" || r.URL.Path != "/custom/confirm" || r.Header.Get("Idempotency-Key") != "confirm-key" {
				t.Fatal("wrong confirm")
			}
			res := response(201, requestJSON())
			res.Header.Set("Location", origin+"/chosen/request")
			return res, nil
		case 3:
			if r.URL.Path != "/chosen/request" || r.Method != "GET" {
				t.Fatal("wrong recovery URL")
			}
			return response(200, requestJSON()), nil
		}
		t.Fatal("unexpected request")
		return nil, nil
	})}
	c, e := NewClient(ClientOptions{SessionURL: origin + "/custom/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if e != nil {
		t.Fatal(e)
	}
	s, e := c.ReadSession(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	s.Options[0].Amount = "99"
	if _, e = c.Confirm(context.Background(), "base_usdc", ""); e == nil {
		t.Fatal("missing key")
	}
	if _, e = c.Confirm(context.Background(), "base_usdc", "confirm-key"); e != nil {
		t.Fatal(e)
	}
	if _, e = c.ReadRequest(context.Background()); e != nil {
		t.Fatal(e)
	}
	if n != 3 {
		t.Fatal(n)
	}
}
func TestHTTPRejectsUnsafeResponseAndSanitizes(t *testing.T) {
	const extended = `{"ippVersion":1,"type":"error","extra":"private","error":{"code":"unavailable","message":"SESSION_TOKEN private","retryable":true,"extra":{}}}`
	for _, test := range []struct {
		name string
		res  *http.Response
		want Error
	}{
		{"redirect", response(302, sessionJSON()), Error{Code: "invalid_message"}},
		{"oversize", response(200, []byte(strings.Repeat("x", MaxResponseBytes+1))), Error{Code: "invalid_message"}},
		{"error", response(503, []byte(extended)), Error{Code: "unavailable", Retryable: true, Status: 503}},
		{"bad retryable", response(503, []byte(strings.Replace(extended, `true`, `"true"`, 1))), Error{Code: "invalid_message"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) { return test.res, nil })}
			c, e := NewClient(ClientOptions{SessionURL: origin + "/custom/session", Token: "SESSION_TOKEN", HTTPClient: h})
			if e != nil {
				t.Fatal(e)
			}
			_, e = c.ReadSession(context.Background())
			var got *Error
			if !errors.As(e, &got) || *got != test.want || strings.Contains(e.Error(), "SESSION_TOKEN") || strings.Contains(e.Error(), "private") {
				t.Fatalf("unexpected error: %#v", e)
			}
		})
	}
}
func TestPollCancellableGETOnlyAndRetryAfter(t *testing.T) {
	n := 0
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		n++
		if r.Method != "GET" {
			t.Fatal("poll mutated")
		}
		res := response(200, sessionJSON())
		res.Header.Set("Retry-After", "5")
		return res, nil
	})}
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/custom/session", Token: "SESSION_TOKEN", HTTPClient: h})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, e := c.WaitForResult(ctx, WaitOptions{Interval: time.Millisecond, Timeout: time.Second})
	if e == nil || n != 1 {
		t.Fatalf("%v polls=%d", e, n)
	}
	var ie *Error
	if !errors.As(e, &ie) || ie.Code != "aborted" {
		t.Fatal(e)
	}
}
func TestImmutableTermsAndTerminalReceipt(t *testing.T) {
	s, _ := ParsePaymentSession(sessionJSON(), origin)
	n := 0
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		n++
		out := clone(s)
		if n == 2 {
			out.Options[0].Amount = "2"
		}
		return response(200, extendedJSON(t, out, n)), nil
	})}
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/custom/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if _, e := c.ReadSession(context.Background()); e != nil {
		t.Fatal(e)
	}
	if _, e := c.ReadSession(context.Background()); e == nil || !same(c.session, s) {
		t.Fatal("terms mutation accepted or cached")
	}
}
func TestMerchantReplayAndPaymentRequired(t *testing.T) {
	s, _ := ParsePaymentSession(sessionJSON(), origin)
	returnURL := "http://merchant.test/orders/1#result"
	s.ReturnURL = &returnURL
	u, _ := CreateCheckoutURL(origin+"/session", "SESSION_TOKEN", "https://dapp.invisipay.fi/checkout")
	co := &Checkout{IPPVersion: 1, Type: "checkout", SessionURL: origin + "/session", CheckoutURL: u, ExpiresAt: s.ExpiresAt}
	res, e := PaymentRequiredResponse(s, co)
	if e != nil {
		t.Fatal(e)
	}
	reads := 0
	c, e := ClientFromPaymentRequired(res, HTTPOptions{HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != co.SessionURL {
			t.Fatal("unexpected session URL", r.URL)
		}
		reads++
		out := clone(s)
		if reads == 2 {
			changed := "http://merchant.test/orders/2"
			out.ReturnURL = &changed
		}
		b, _ := json.Marshal(out)
		return response(200, b), nil
	})}})
	if e != nil {
		t.Fatal(e)
	}
	if c.session.ReturnURL == nil || *c.session.ReturnURL != returnURL {
		t.Fatal("402 did not preserve returnUrl")
	}
	if session, err := c.ReadSession(context.Background()); err != nil || session.ReturnURL == nil || *session.ReturnURL != returnURL {
		t.Fatalf("GET did not preserve returnUrl: %v", err)
	}
	if _, err := c.ReadSession(context.Background()); err == nil {
		t.Fatal("returnUrl changed after the first read")
	}
	input := CheckoutInput{IPPVersion: 1, Mode: Payment, Options: s.Options, ExpiresAt: s.ExpiresAt, ReturnURL: &returnURL}
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "merchant.test" || r.Method != "POST" || r.Header.Get("Idempotency-Key") != "create-key" {
			t.Fatal("wrong creation")
		}
		var sent CheckoutInput
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil || sent.ReturnURL == nil || *sent.ReturnURL != returnURL {
			t.Fatalf("creation did not send returnUrl: %v", err)
		}
		b, _ := json.Marshal(co)
		return response(201, b), nil
	})}
	m, e := NewMerchantClient(MerchantClientOptions{CreateURL: "https://merchant.test/create", Token: "MERCHANT_TOKEN", HTTPOptions: HTTPOptions{HTTPClient: h}})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = m.CreateCheckout(context.Background(), input, "create-key"); e != nil {
		t.Fatal(e)
	}
}

func TestMerchantLogoAcrossPaymentRequiredAndReads(t *testing.T) {
	const sessionURL, token = origin + "/session", "SESSION_TOKEN"
	s, err := ParsePaymentSession(sessionJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	u, err := CreateCheckoutURL(sessionURL, token, "")
	if err != nil {
		t.Fatal(err)
	}
	co := &Checkout{IPPVersion: 1, Type: "checkout", SessionURL: sessionURL, CheckoutURL: u, ExpiresAt: s.ExpiresAt}
	for _, logo := range []string{"http://cdn.example/logo.png", "https://cdn.example/%53ESSION_TOKEN.png"} {
		s.Merchant.LogoURL = &logo
		res, err := PaymentRequiredResponse(s, co)
		if err != nil {
			t.Fatal(err)
		}
		body, err := readResponse(res)
		if err != nil || bytes.Contains(body, []byte(`"logoUrl"`)) || s.Merchant.LogoURL == nil || *s.Merchant.LogoURL != logo {
			t.Fatalf("402 did not filter the logo independently: %v", err)
		}
	}
	s.Merchant.LogoURL = new("https://cdn.example/one.png")
	res, err := PaymentRequiredResponse(s, co)
	if err != nil {
		t.Fatal(err)
	}
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.String() != sessionURL {
			t.Fatal("unexpected request")
		}
		return response(200, encoded(t, s)), nil
	})}
	c, err := ClientFromPaymentRequired(res, HTTPOptions{HTTPClient: h})
	if err != nil || !same(c.session, s) {
		t.Fatalf("402 lost valid logo: %v", err)
	}
	for _, logo := range []*string{new("https://cdn.example/two.png"), nil, new("https://cdn.example/one.png")} {
		s.Merchant.LogoURL = logo
		if got, err := c.ReadSession(t.Context()); err != nil || !same(got, s) || !same(c.session, s) {
			t.Fatalf("logo change not reflected in session: %v", err)
		}
	}
	s.Merchant.LogoURL = new("https://cdn.example/" + token)
	if got, err := c.ReadSession(t.Context()); err != nil || got.Merchant.LogoURL != nil || c.session.Merchant.LogoURL != nil {
		t.Fatalf("session token in logo was not filtered: %v", err)
	}
	s.Merchant.Name = "Other Store"
	if _, err := c.ReadSession(t.Context()); err == nil {
		t.Fatal("accepted changed merchant name")
	}
}

func TestReturnURLRejectsSessionCredential(t *testing.T) {
	const sessionURL, token = origin + "/session", "SESSION_TOKEN"
	checkoutURL, err := CreateCheckoutURL(sessionURL, token, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{
		"http://merchant.test/orders/" + token,
		"merchant-app://orders/1#%53ESSION_TOKEN",
	} {
		s, err := ParsePaymentSession(sessionJSON(), origin)
		if err != nil {
			t.Fatal(err)
		}
		s.ReturnURL = &address
		checkout := &Checkout{IPPVersion: 1, Type: "checkout", SessionURL: sessionURL, CheckoutURL: checkoutURL, ExpiresAt: s.ExpiresAt}
		if _, err = PaymentRequiredResponse(s, checkout); err == nil {
			t.Fatal("402 included a credential in returnUrl")
		}
		body, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		h := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return response(200, body), nil
		})}
		c, err := NewClient(ClientOptions{SessionURL: sessionURL, Token: token, HTTPClient: h})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.ReadSession(context.Background()); err == nil {
			t.Fatal("read accepted a credential in returnUrl")
		}
	}
}

func TestCancellationAndDeclaredResponseBound(t *testing.T) {
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() })}
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	_, e := c.ReadSession(ctx)
	var ie *Error
	if !errors.As(e, &ie) || ie.Code != "aborted" {
		t.Fatalf("cancellation: %v", e)
	}
	for _, length := range []string{"1048577", "garbage"} {
		res := response(200, sessionJSON())
		res.Header.Set("Content-Length", length)
		if _, e = readResponse(res); e == nil {
			t.Fatal("accepted declared length", length)
		}
	}
}
func TestErrorStringNeverReflectsRemoteCode(t *testing.T) {
	if strings.Contains((&Error{Code: "private_secret"}).Error(), "private_secret") {
		t.Fatal("untrusted error code echoed")
	}
}
func TestMetadataNegativeZero(t *testing.T) {
	data := strings.Replace(string(sessionJSON()), `"count":0`, `"count":-0`, 1)
	if _, e := ParsePaymentSession([]byte(data), origin); e != nil {
		t.Fatal(e)
	}
}

func confirmedPaymentSession(t *testing.T) *PaymentSession {
	t.Helper()
	s, err := ParsePaymentSession(sessionJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	id := "req_test"
	evidence := "confirmed"
	s.ActiveRequestID = &id
	s.Status = "succeeded"
	s.EvidenceStatus = &evidence
	s.Links.Request = &Link{Href: origin + "/read", Method: "GET"}
	s.Receipt = &Receipt{Network: "eip155:8453", ProtocolAddress: protocolAddress, TransactionHash: hash, Commitment: hash, BlockNumber: "38000000", BlockHash: hash, CompletedAt: "2026-11-17T08:03:00Z"}
	return s
}

func TestTerminalStateAndReceiptImmutable(t *testing.T) {
	s := confirmedPaymentSession(t)
	for _, change := range []func(*PaymentSession){func(v *PaymentSession) { v.Status = "processing"; v.Receipt = nil; v.EvidenceStatus = nil }, func(v *PaymentSession) { v.Receipt.BlockNumber = "38000001" }} {
		n := 0
		h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			n++
			v := clone(s)
			if n > 1 {
				change(v)
			}
			return response(200, extendedJSON(t, v, n)), nil
		})}
		c, _ := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
		if _, e := c.ReadSession(context.Background()); e != nil {
			t.Fatal(e)
		}
		if _, e := c.ReadSession(context.Background()); e == nil || !same(c.session, s) {
			t.Fatal("terminal state or receipt mutation accepted or cached")
		}
	}
}

func TestCredentialOptionalKeyAndAssociation(t *testing.T) {
	n := 0
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		n++
		switch n {
		case 1:
			return response(200, sessionJSON()), nil
		case 2:
			res := response(201, requestJSON())
			res.Header.Set("Location", origin+"/request")
			return res, nil
		case 3:
			if r.URL.Path != "/custom/hints" || r.Method != "POST" || r.Header.Get("Idempotency-Key") != "" {
				t.Fatal("credential endpoint/key")
			}
			return response(202, []byte(`{"ippVersion":1,"type":"credential_acknowledgement","sessionId":"ses_test","requestId":"req_test","status":"accepted"}`)), nil
		}
		t.Fatal("unexpected call")
		return nil, nil
	})}
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if _, e := c.Confirm(context.Background(), "base_usdc", "confirm-key"); e != nil {
		t.Fatal(e)
	}
	credential := Credential{IPPVersion: 1, Type: "credential", Mode: Payment, Method: "invisi", SessionID: "wrong", RequestID: "req_test", Proof: Proof{Type: "note", TransactionHash: hash, Commitment: hash}}
	if _, e := c.SubmitCredential(context.Background(), credential, ""); e == nil {
		t.Fatal("unrelated credential accepted")
	}
	credential.SessionID = "ses_test"
	if _, e := c.SubmitCredential(context.Background(), credential, ""); e != nil {
		t.Fatal(e)
	}
	if n != 3 {
		t.Fatal(n)
	}
}

func TestCredentialAcknowledgementExtensions(t *testing.T) {
	const body = `{"ippVersion":1,"type":"credential_acknowledgement","sessionId":"ses_test","requestId":"req_test","status":"accepted","extra":{},"requestid":"other"}`
	request, err := ParsePaymentRequest(requestJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	credential := Credential{IPPVersion: 1, Type: "credential", Mode: Payment, Method: "invisi", SessionID: request.SessionID, RequestID: request.RequestID, Proof: Proof{Type: "note", TransactionHash: hash, Commitment: hash}}
	submit := func(reply string) (*CredentialAcknowledgement, error) {
		h := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return response(202, []byte(reply)), nil
		})}
		c, err := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
		if err != nil {
			t.Fatal(err)
		}
		c.request = request
		return c.SubmitCredential(context.Background(), credential, "")
	}
	ack, err := submit(body)
	if err != nil || ack == nil || ack.RequestID != request.RequestID || ack.SessionID != request.SessionID || ack.Status != "accepted" {
		t.Fatalf("unexpected acknowledgement: %#v, %v", ack, err)
	}
	for _, value := range []string{"ses_test", "req_test", "accepted"} {
		if _, err := submit(strings.Replace(body, value, "wrong", 1)); err == nil {
			t.Fatalf("accepted acknowledgement with invalid %q", value)
		}
	}
}

func TestRetryableErrorPollingRecoversByGET(t *testing.T) {
	n := 0
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		n++
		if r.Method != "GET" {
			t.Fatal("poll mutated")
		}
		if n <= 2 {
			busy := ErrorMessage{IPPVersion: 1, Type: "error", Error: ErrorDetails{Code: "busy", Message: "private SESSION_TOKEN", Retryable: true}}
			res := response([]int{429, 503}[n-1], extendedJSON(t, busy, n))
			res.Header.Set("Retry-After", "0")
			return res, nil
		}
		s, _ := ParsePaymentSession(sessionJSON(), origin)
		s.Status = "failed"
		reason := "expired"
		s.FailureReason = &reason
		return response(200, extendedJSON(t, s, n)), nil
	})}
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	s, e := c.WaitForResult(context.Background(), WaitOptions{Timeout: time.Second})
	if e != nil || s.Status != "failed" || n != 3 {
		t.Fatal(s, e, n)
	}
}

func TestWaitForResultWaitsForConfirmedEvidence(t *testing.T) {
	s := confirmedPaymentSession(t)
	evidenceStatuses := []string{"reconciling", "disputed", "confirmed"}
	polls := 0
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || polls >= len(evidenceStatuses) {
			t.Fatalf("unexpected poll %d using %s", polls+1, r.Method)
		}
		s.EvidenceStatus = &evidenceStatuses[polls]
		polls++
		body, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		res := response(http.StatusOK, body)
		res.Header.Set("Retry-After", "0")
		return res, nil
	})}
	c, err := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.WaitForResult(context.Background(), WaitOptions{Interval: time.Minute, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if polls != len(evidenceStatuses) || result.Status != "succeeded" || result.EvidenceStatus == nil || *result.EvidenceStatus != "confirmed" {
		t.Fatalf("expected confirmed success after %d polls, got %+v after %d polls", len(evidenceStatuses), result, polls)
	}
}

func TestWaitForResultTimesOutWhileReconciling(t *testing.T) {
	s := confirmedPaymentSession(t)
	evidence := "reconciling"
	s.EvidenceStatus = &evidence
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	h := &http.Client{Transport: transportFunc(func(_ *http.Request) (*http.Response, error) {
		return response(http.StatusOK, body), nil
	})}
	c, err := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.WaitForResult(context.Background(), WaitOptions{Timeout: 50 * time.Millisecond})
	var ippErr *Error
	if result != nil || !errors.As(err, &ippErr) || ippErr.Code != "timeout" || !ippErr.Retryable {
		t.Fatalf("expected retryable timeout, got result=%+v error=%v", result, err)
	}
}

func creditMessages(t *testing.T) (*PaymentSession, *Request) {
	t.Helper()
	data, e := os.ReadFile("testdata/ipp-wire-vectors.json")
	if e != nil {
		t.Fatal(e)
	}
	var corpus struct {
		Cases []struct {
			Kind  string
			Valid bool
			JSON  string
		}
	}
	if e = json.Unmarshal(data, &corpus); e != nil {
		t.Fatal(e)
	}
	var session *PaymentSession
	var request *Request
	for _, v := range corpus.Cases {
		if !v.Valid {
			continue
		}
		switch v.Kind {
		case "session":
			candidate, e := ParsePaymentSession([]byte(v.JSON), origin)
			if e == nil && candidate.Mode == Credit && candidate.Status == "open" {
				session = candidate
			}
		case "request":
			candidate, e := ParsePaymentRequest([]byte(v.JSON), origin)
			if e == nil && candidate.Mode == Credit && candidate.Status == "requires_action" {
				request = candidate
			}
		}
		if session != nil && request != nil {
			break
		}
	}
	if session == nil || request == nil {
		t.Fatal("missing valid credit corpus fixtures")
	}
	return session, request
}
func TestRecoveryRejectsKnownCreditKeyInSessionLinks(t *testing.T) {
	for _, field := range []string{"request", "confirm"} {
		for _, encoded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/encoded=%v", field, encoded), func(t *testing.T) {
				s, request := creditMessages(t)
				key := request.Credit.CreditSharedKey
				if encoded {
					key = "%30" + key[1:]
				}
				poisoned := clone(s)
				poisoned.ActiveRequestID = &request.RequestID
				poisoned.Status = request.Status
				poisoned.Links.Request = &Link{Href: origin + "/original", Method: "GET"}
				if field == "request" {
					poisoned.Links.Request.Href = origin + "/recovery/" + key
				} else {
					poisoned.Links.Confirm.Href = origin + "/confirm/" + key
				}
				calls := 0
				h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if strings.Contains(r.URL.Path, request.Credit.CreditSharedKey) {
						t.Fatal("private credit key was sent in URL")
					}
					switch calls {
					case 1:
						b, _ := json.Marshal(s)
						return response(200, b), nil
					case 2:
						b, _ := json.Marshal(request)
						res := response(201, b)
						res.Header.Set("Location", origin+"/original")
						return res, nil
					case 3:
						b, _ := json.Marshal(poisoned)
						return response(200, b), nil
					case 4:
						if r.Method != "GET" || r.URL.String() != origin+"/original" {
							t.Fatal("rejected links changed recovery URL")
						}
						b, _ := json.Marshal(request)
						return response(200, b), nil
					}
					t.Fatal("unexpected request")
					return nil, nil
				})}
				client, e := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
				if e != nil {
					t.Fatal(e)
				}
				if _, e = client.Confirm(context.Background(), request.OptionID, "confirm-key"); e != nil {
					t.Fatal(e)
				}
				if _, e = client.ReadSession(context.Background()); e == nil {
					t.Fatal("accepted private credit key in session link")
				}
				if _, e = client.ReadRequest(context.Background()); e != nil {
					t.Fatal(e)
				}
				if calls != 4 {
					t.Fatal(calls)
				}
			})
		}
	}
}
func TestCreditRequestFiltersCachedMerchantLogo(t *testing.T) {
	s, r := creditMessages(t)
	s.Status, s.ActiveRequestID = r.Status, &r.RequestID
	s.Links.Request = &Link{Href: origin + "/read", Method: "GET"}
	key := r.Credit.CreditSharedKey
	s.Merchant.LogoURL = new("https://cdn.example/%30" + key[1:])
	c, err := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.acceptSession(s); err != nil || c.session.Merchant.LogoURL == nil {
		t.Fatalf("initial credit session: %v", err)
	}
	changed := clone(r)
	changed.Credit.SingleLimit = "1"
	if _, err := c.acceptRequest(encoded(t, changed)); err == nil || c.session.Merchant.LogoURL == nil {
		t.Fatal("invalid credit request accepted or changed the cached logo")
	}
	if _, err := c.acceptRequest(encoded(t, r)); err != nil || c.session.Merchant.LogoURL != nil {
		t.Fatalf("cached logo was not screened against the credit key: %v", err)
	}
	s.Merchant.LogoURL = new("https://cdn.example/" + key)
	if err := c.acceptSession(s); err != nil || s.Merchant.LogoURL != nil || c.session.Merchant.LogoURL != nil {
		t.Fatalf("credit key in refreshed logo was not filtered: %v", err)
	}
}

func TestNewCreditRequestRejectsPrivateKeyInExistingSessionLink(t *testing.T) {
	s, r := creditMessages(t)
	s.Links.Confirm.Href = origin + "/confirm/" + r.Credit.CreditSharedKey
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN"})
	c.session = s
	b, _ := json.Marshal(r)
	if _, e := c.acceptRequest(b); e == nil {
		t.Fatal("new key did not screen existing link")
	}
}

func TestBuyerResponseExtensions(t *testing.T) {
	t.Run("payment", func(t *testing.T) {
		s, err := ParsePaymentSession(sessionJSON(), origin)
		if err != nil {
			t.Fatal(err)
		}
		r, err := ParsePaymentRequest(requestJSON(), origin)
		if err != nil {
			t.Fatal(err)
		}
		testBuyerFlow(t, s, r, confirmedPaymentSession(t).Receipt)
	})
	for _, initial := range []bool{false, true} {
		t.Run(fmt.Sprintf("credit/initial=%t", initial), func(t *testing.T) {
			s, r := creditMessages(t)
			receipt := new(Receipt)
			if err := json.Unmarshal(encoded(t, initialReceiptMap()), receipt); err != nil {
				t.Fatal(err)
			}
			receipt.ExpiresAt = r.Credit.ExpiresAt
			if initial {
				s.Options[0].Credit.InitialPayment = &InitialPaymentTerms{Amount: "5"}
				r.Credit.InitialPayment = &InitialPaymentTerms{Amount: "5"}
			} else {
				receipt.InitialPayment = nil
				receipt.CreditStatus = "active"
			}
			testBuyerFlow(t, s, r, receipt)
		})
	}
}

func testBuyerFlow(t *testing.T, open *PaymentSession, request *Request, receipt *Receipt) {
	t.Helper()
	const sessionURL, location = origin + "/session", origin + "/from-confirm"
	active := clone(open)
	active.Status, active.ActiveRequestID = request.Status, &request.RequestID
	active.Links.Request = &Link{Method: "GET", Href: origin + "/from-session"}
	processing := clone(active)
	processing.Status = "processing"
	provisional := clone(active)
	provisional.Status, provisional.Receipt, provisional.EvidenceStatus = "succeeded", receipt, new("provisional")
	confirmed := clone(provisional)
	confirmed.EvidenceStatus = new("confirmed")
	proof := Proof{Type: "note", TransactionHash: receipt.TransactionHash, Commitment: receipt.Commitment}
	if request.Mode == Credit {
		proof.Type, proof.Owner, proof.GrantID = "credit_created", receipt.Owner, receipt.GrantID
	}
	credential := Credential{IPPVersion: 1, Type: "credential", Mode: request.Mode, Method: request.Method, SessionID: open.SessionID, RequestID: request.RequestID, Proof: proof}
	ack := &CredentialAcknowledgement{IPPVersion: 1, Type: "credential_acknowledgement", SessionID: open.SessionID, RequestID: request.RequestID, Status: "accepted"}

	steps := []struct {
		method, url string
		status      int
		body        []byte
	}{
		{"GET", sessionURL, 200, encoded(t, open)},
		{"POST", open.Links.Confirm.Href, 201, extendedJSON(t, request, 1)},
		{"GET", location, 200, extendedJSON(t, request, 2)},
		{"GET", sessionURL, 200, extendedJSON(t, active, 1)},
		{"GET", active.Links.Request.Href, 200, encoded(t, request)},
		{"POST", request.Links.Credentials.Href, 202, extendedJSON(t, ack, 1)},
		{"GET", sessionURL, 200, extendedJSON(t, processing, 2)},
		{"GET", sessionURL, 200, extendedJSON(t, provisional, 3)},
		{"GET", sessionURL, 200, encoded(t, confirmed)},
	}
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if len(steps) == 0 || r.Method != steps[0].method || r.URL.String() != steps[0].url {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		step := steps[0]
		steps = steps[1:]
		res := response(step.status, step.body)
		if r.Method == "POST" {
			if r.Body == nil {
				t.Fatal("missing POST body")
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if step.status == 201 {
				confirm, err := DecodeJSON(body)
				if err != nil || !same(confirm, map[string]any{"optionId": request.OptionID}) {
					t.Fatal("unexpected confirmation body")
				}
				res.Header.Set("Location", location)
			} else if sent, err := ParseCredential(body, request); err != nil || !same(sent, &credential) {
				t.Fatal("unexpected credential body")
			}
		}
		return res, nil
	})}
	checkout, err := CreateCheckoutURL(sessionURL, "SESSION_TOKEN", "")
	if err != nil {
		t.Fatal(err)
	}
	required := response(402, extendedJSON(t, open, 1))
	required.Header.Set("Link", fmt.Sprintf(`<%s>; rel="ipp-session", <%s>; rel="ipp-checkout"`, sessionURL, checkout))
	c, err := ClientFromPaymentRequired(required, HTTPOptions{HTTPClient: h})
	if err != nil || !same(c.session, open) {
		t.Fatalf("402 session: %v", err)
	}
	check := func(got, cached, want any, err error) {
		t.Helper()
		if err != nil || !same(got, want) || !same(cached, want) || !bytes.Equal(encoded(t, got), encoded(t, want)) {
			t.Fatalf("unexpected %T or cached value: %v", want, err)
		}
	}
	ctx := t.Context()
	s, err := c.ReadSession(ctx)
	check(s, c.session, open, err)
	r, err := c.Confirm(ctx, request.OptionID, "confirm-key")
	check(r, c.request, request, err)
	r, err = c.ReadRequest(ctx)
	check(r, c.request, request, err)
	s, err = c.ReadSession(ctx)
	check(s, c.session, active, err)
	r, err = c.ReadRequest(ctx)
	check(r, c.request, request, err)

	got, err := c.SubmitCredential(ctx, credential, "")
	if err != nil || !same(got, ack) {
		t.Fatalf("credential acknowledgement: %v", err)
	}
	s, err = c.WaitForResult(ctx, WaitOptions{Interval: time.Millisecond, Timeout: time.Second})
	check(s, c.session, confirmed, err)
	if len(steps) != 0 {
		t.Fatalf("skipped %d HTTP calls", len(steps))
	}
}

func TestReadRequestRejectsChangedTermsWithExtensions(t *testing.T) {
	payment, err := ParsePaymentSession(sessionJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	pay, err := ParsePaymentRequest(requestJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	credit, grant := creditMessages(t)
	credit.Options[0].Credit.InitialPayment = &InitialPaymentTerms{Amount: "5"}
	grant.Credit.InitialPayment = &InitialPaymentTerms{Amount: "5"}
	for _, test := range []struct {
		name    string
		session *PaymentSession
		request *Request
		change  func(*Request)
	}{
		{"recipient", payment, pay, func(r *Request) { r.Payment.Recipient.Identity = "0x" + strings.Repeat("02", 32) }},
		{"limit", credit, grant, func(r *Request) { r.Credit.SingleLimit = "1" }},
		{"initial payment", credit, grant, func(r *Request) { r.Credit.InitialPayment.Amount = "6" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			active := clone(test.session)
			active.Status, active.ActiveRequestID = test.request.Status, &test.request.RequestID
			active.Links.Request = &Link{Method: "GET", Href: origin + "/read"}
			body := extendedJSON(t, test.request, 1)
			h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/session" {
					return response(200, encoded(t, active)), nil
				}
				return response(200, body), nil
			})}
			c, err := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.ReadRequest(t.Context()); err != nil {
				t.Fatal(err)
			}
			changed := clone(test.request)
			test.change(changed)
			body = extendedJSON(t, changed, 2)
			if _, err := ParsePaymentRequest(body, origin); err != nil {
				t.Fatal("changed request must be valid in isolation", err)
			}
			if _, err := c.ReadRequest(t.Context()); err == nil || !same(c.request, test.request) || !same(c.session, active) {
				t.Fatal("changed terms accepted or cached")
			}
		})
	}
}
