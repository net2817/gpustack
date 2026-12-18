package cloudgw

// billing_test.go：计费集成（超额闸门 + finish 扣费调用）。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeBilling struct {
	exceeded map[string]bool
	charges  []string
}

func (f *fakeBilling) Charge(keyName, model string, prompt, cached, completion int64) (float64, int64, bool, error) {
	f.charges = append(f.charges, keyName+"|"+model)
	return 0.001, 999, false, nil
}

func (f *fakeBilling) IsExceeded(keyName string) (bool, error) {
	return f.exceeded[keyName], nil
}

func up200() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
}

func TestBillingExceededGate(t *testing.T) {
	up := up200()
	defer up.Close()
	fb := &fakeBilling{exceeded: map[string]bool{"biz": true}}
	g, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k-x", Name: "biz", Project: "p"}},
		Routes: map[string][]Target{"r": {{Model: "m", Weight: 1, URL: up.URL}}},
	}, &captureMeter{})
	g.WithBilling(fb)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"r","messages":[]}`))
	r.Header.Set("X-API-Key", "k-x")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 429 {
		t.Errorf("超额应 429，得到 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "额度已耗尽") {
		t.Errorf("文案不符: %s", w.Body.String())
	}
}

func TestBillingChargeOnFinish(t *testing.T) {
	up := up200()
	defer up.Close()
	fb := &fakeBilling{}
	g, _ := New(&Config{
		Keys:   []KeyConfig{{Key: "k-ok", Name: "biz2", Project: "p"}},
		Routes: map[string][]Target{"r": {{Model: "m", Weight: 1, URL: up.URL}}},
	}, &captureMeter{})
	g.WithBilling(fb)
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"r","messages":[]}`))
	r.Header.Set("X-API-Key", "k-ok")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("请求 %d", w.Code)
	}
	if len(fb.charges) != 1 || !strings.HasPrefix(fb.charges[0], "biz2|r") {
		t.Errorf("finish 应计费: %v", fb.charges)
	}
}
