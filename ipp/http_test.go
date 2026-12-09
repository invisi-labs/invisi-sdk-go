package ipp

import (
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
	for _, test := range []struct {
		name string
		res  *http.Response
	}{{"redirect", response(302, sessionJSON())}, {"oversize", response(200, []byte(strings.Repeat("x", MaxResponseBytes+1)))}, {"error", response(503, []byte(`{"ippVersion":1,"type":"error","error":{"code":"unavailable","message":"SESSION_TOKEN private","retryable":true}}`))}} {
		t.Run(test.name, func(t *testing.T) {
			h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) { return test.res, nil })}
			c, e := NewClient(ClientOptions{SessionURL: origin + "/custom/session", Token: "SESSION_TOKEN", HTTPClient: h})
			if e != nil {
				t.Fatal(e)
			}
			_, e = c.ReadSession(context.Background())
			if e == nil || strings.Contains(e.Error(), "SESSION_TOKEN") || strings.Contains(e.Error(), "private") {
				t.Fatal(e)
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
		b, _ := json.Marshal(out)
		return response(200, b), nil
	})}
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/custom/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if _, e := c.ReadSession(context.Background()); e != nil {
		t.Fatal(e)
	}
	if _, e := c.ReadSession(context.Background()); e == nil {
		t.Fatal("terms mutation accepted")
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
			b, _ := json.Marshal(v)
			return response(200, b), nil
		})}
		c, _ := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
		if _, e := c.ReadSession(context.Background()); e != nil {
			t.Fatal(e)
		}
		if _, e := c.ReadSession(context.Background()); e == nil {
			t.Fatal("terminal state or receipt changed")
		}
	}
}

func checkoutReadSequence(t *testing.T, replies ...any) *Client {
	t.Helper()
	bodies := make([][]byte, len(replies))
	for i, reply := range replies {
		bodies[i] = encoded(t, reply)
	}
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || len(bodies) == 0 {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
		res := response(http.StatusOK, bodies[0])
		bodies = bodies[1:]
		res.Header.Set("Retry-After", "0")
		return res, nil
	})}
	c, err := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReadSessionProvisionalTransitions(t *testing.T) {
	confirmed := confirmedPaymentSession(t)
	provisional := clone(confirmed)
	provisional.EvidenceStatus = new("provisional")
	withdrawn := func(status string) *PaymentSession {
		s := clone(provisional)
		s.Status, s.Receipt, s.EvidenceStatus = status, nil, nil
		if status == "failed" {
			s.FailureReason = new("expired")
		}
		return s
	}
	replacement := func(evidence string) *PaymentSession {
		s := clone(provisional)
		s.EvidenceStatus = &evidence
		s.Receipt.BlockNumber = "38000001"
		return s
	}
	reconciling := clone(confirmed)
	reconciling.EvidenceStatus = new("reconciling")
	disputed := clone(confirmed)
	disputed.EvidenceStatus = new("disputed")
	differentRequest := replacement("provisional")
	differentRequest.ActiveRequestID = new("req_other")
	differentTerms := replacement("provisional")
	differentTerms.Options[0].Amount = "20000000"

	for _, test := range []struct {
		name    string
		before  *PaymentSession
		after   *PaymentSession
		allowed bool
	}{
		{"withdrawn to requires_action", provisional, withdrawn("requires_action"), true},
		{"withdrawn to processing", provisional, withdrawn("processing"), true},
		{"expired", provisional, withdrawn("failed"), true},
		{"replacement provisional receipt", provisional, replacement("provisional"), true},
		{"replacement confirmed receipt", provisional, replacement("confirmed"), true},
		{"replacement disputed receipt", provisional, replacement("disputed"), true},
		{"provisional to reconciling", provisional, reconciling, false},
		{"confirmed to provisional", confirmed, provisional, false},
		{"reconciling to provisional", reconciling, provisional, false},
		{"disputed to provisional", disputed, provisional, false},
		{"reconciling receipt replaced", reconciling, replacement("confirmed"), false},
		{"disputed success withdrawn", disputed, withdrawn("processing"), false},
		{"failed to provisional", withdrawn("failed"), provisional, false},
		{"different request", provisional, differentRequest, false},
		{"different terms", provisional, differentTerms, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := checkoutReadSequence(t, test.before, test.after)
			if _, err := c.ReadSession(context.Background()); err != nil {
				t.Fatal(err)
			}
			got, err := c.ReadSession(context.Background())
			if !test.allowed {
				if err == nil {
					t.Fatal("accepted invalid transition")
				}
				return
			}
			if err != nil || !same(got, test.after) {
				t.Fatalf("unexpected session after transition: %v, %v", got, err)
			}
		})
	}

	t.Run("confirmed reconciles without becoming provisional", func(t *testing.T) {
		ctx := context.Background()
		c := checkoutReadSequence(t, confirmed, reconciling, provisional)
		for _, want := range []*PaymentSession{confirmed, reconciling} {
			got, err := c.ReadSession(ctx)
			if err != nil || !same(got, want) {
				t.Fatalf("unexpected session: %v, %v", got, err)
			}
		}
		if _, err := c.ReadSession(ctx); err == nil {
			t.Fatal("accepted provisional evidence after confirmed success")
		}
	})
}

func TestReadSessionProvisionalReplacementMustMatchRequest(t *testing.T) {
	provisional := confirmedPaymentSession(t)
	provisional.EvidenceStatus = new("provisional")
	request, err := ParsePaymentRequest(requestJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	inconsistent := clone(provisional)
	inconsistent.Receipt.ProtocolAddress = address
	c := checkoutReadSequence(t, provisional, request, inconsistent)
	if _, err := c.ReadSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadRequest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadSession(context.Background()); err == nil {
		t.Fatal("accepted receipt that does not match the active request")
	}
}

func TestReadRequestPaymentSuccessWithoutFinalSession(t *testing.T) {
	pending := confirmedPaymentSession(t)
	pending.Status, pending.Receipt, pending.EvidenceStatus = "processing", nil, nil
	request, err := ParsePaymentRequest(requestJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	succeeded := clone(request)
	succeeded.Status = "succeeded"

	for _, status := range []string{"requires_action", "processing", "failed"} {
		t.Run(status, func(t *testing.T) {
			next := clone(request)
			next.Status = status
			if status == "failed" {
				next.FailureReason = new("expired")
			}
			changed := clone(next)
			changed.CreatedAt = "2026-11-17T08:01:00Z"
			c := checkoutReadSequence(t, pending, succeeded, changed, next)
			ctx := context.Background()
			if got, err := c.ReadRequest(ctx); err != nil || !same(got, succeeded) {
				t.Fatalf("expected successful request snapshot, got %v, %v", got, err)
			}
			if _, err := c.ReadRequest(ctx); err == nil {
				t.Fatal("accepted changed request creation time")
			}
			if got, err := c.ReadRequest(ctx); err != nil || !same(got, next) {
				t.Fatalf("expected %s snapshot, got %v, %v", status, got, err)
			}
			if !same(c.request, next) {
				t.Fatal("request cache was not updated")
			}
		})
	}
}

func TestReadRequestPaymentSessionLocksFinalSuccess(t *testing.T) {
	pending, err := ParsePaymentRequest(requestJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	succeeded := clone(pending)
	succeeded.Status = "succeeded"

	for _, evidence := range []string{"confirmed", "reconciling", "disputed"} {
		t.Run(evidence, func(t *testing.T) {
			final := confirmedPaymentSession(t)
			final.EvidenceStatus = &evidence
			c := checkoutReadSequence(t, final, pending, succeeded, pending)
			ctx := context.Background()
			if _, err := c.ReadRequest(ctx); err == nil {
				t.Fatal("accepted first non-successful request after final session")
			}
			if got, err := c.ReadRequest(ctx); err != nil || !same(got, succeeded) {
				t.Fatalf("expected successful request, got %v, %v", got, err)
			}
			if _, err := c.ReadRequest(ctx); err == nil || !same(c.request, succeeded) {
				t.Fatal("allowed a final request to regress")
			}
		})
	}
}

func TestConfirmReplayPaymentRequestUsesSessionFinality(t *testing.T) {
	provisional := confirmedPaymentSession(t)
	provisional.EvidenceStatus = new("provisional")
	withdrawn := clone(provisional)
	withdrawn.Status, withdrawn.Receipt, withdrawn.EvidenceStatus = "requires_action", nil, nil
	request, err := ParsePaymentRequest(requestJSON(), origin)
	if err != nil {
		t.Fatal(err)
	}
	succeeded := clone(request)
	succeeded.Status = "succeeded"
	failed := clone(request)
	failed.Status, failed.FailureReason = "failed", new("expired")
	changedFailure := clone(failed)
	changedFailure.FailureReason = new("closed")
	replies := []struct {
		method string
		value  any
	}{
		{http.MethodGet, provisional},
		{http.MethodPost, succeeded},
		{http.MethodGet, withdrawn},
		{http.MethodPost, request},
		{http.MethodPost, failed},
		{http.MethodPost, changedFailure},
	}
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if len(replies) == 0 || r.Method != replies[0].method {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
		}
		res := response(http.StatusOK, encoded(t, replies[0].value))
		replies = replies[1:]
		if r.Method == http.MethodPost {
			if r.Header.Get("Idempotency-Key") != "same-key" {
				t.Fatal("unexpected confirmation key")
			}
			res.Header.Set("Location", origin+"/read")
		}
		return res, nil
	})}
	c, err := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if got, err := c.Confirm(ctx, request.OptionID, "same-key"); err != nil || !same(got, succeeded) {
		t.Fatalf("expected successful confirmation snapshot, got %v, %v", got, err)
	}
	if _, err := c.ReadSession(ctx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []*Request{request, failed} {
		if got, err := c.Confirm(ctx, request.OptionID, "same-key"); err != nil || !same(got, want) {
			t.Fatalf("expected replay with status %s, got %v, %v", want.Status, got, err)
		}
	}
	if _, err := c.Confirm(ctx, request.OptionID, "same-key"); err == nil || !same(c.request, failed) {
		t.Fatal("allowed the failure reason to change")
	}
}

func TestWaitForResultWaitsThroughProvisionalWithdrawal(t *testing.T) {
	provisional := confirmedPaymentSession(t)
	provisional.EvidenceStatus = new("provisional")
	withdrawn := clone(provisional)
	withdrawn.Status, withdrawn.Receipt, withdrawn.EvidenceStatus = "requires_action", nil, nil
	confirmed := confirmedPaymentSession(t)
	confirmed.Receipt.BlockNumber = "38000001"
	c := checkoutReadSequence(t, provisional, withdrawn, confirmed)
	got, err := c.WaitForResult(context.Background(), WaitOptions{Interval: time.Minute, Timeout: time.Second})
	if err != nil || !same(got, confirmed) {
		t.Fatalf("expected confirmed session after withdrawal, got %v, %v", got, err)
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
func TestRetryableErrorPollingRecoversByGET(t *testing.T) {
	n := 0
	h := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		n++
		if r.Method != "GET" {
			t.Fatal("poll mutated")
		}
		if n == 1 {
			res := response(503, []byte(`{"ippVersion":1,"type":"error","error":{"code":"busy","message":"private SESSION_TOKEN","retryable":true}}`))
			res.Header.Set("Retry-After", "0")
			return res, nil
		}
		s, _ := ParsePaymentSession(sessionJSON(), origin)
		s.Status = "failed"
		reason := "expired"
		s.FailureReason = &reason
		b, _ := json.Marshal(s)
		return response(200, b), nil
	})}
	c, _ := NewClient(ClientOptions{SessionURL: origin + "/session", Token: "SESSION_TOKEN", HTTPClient: h})
	s, e := c.WaitForResult(context.Background(), WaitOptions{Timeout: time.Second})
	if e != nil || s.Status != "failed" || n != 2 {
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
