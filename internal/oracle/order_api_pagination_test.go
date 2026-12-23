// Copyright 2026 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package oracle

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/blinklabs-io/shai/common"
)

type orderPage struct {
	Orders     []*OrderState `json:"orders"`
	Count      int           `json:"count"`
	NextCursor string        `json:"nextCursor"`
}

type apiError struct {
	Code string `json:"code"`
}

func paginationTestOracle(
	network string,
	orders map[string]int,
) *Oracle {
	o := &Oracle{orders: map[string]*OrderState{}}
	for protocol, count := range orders {
		for i := range count {
			id := fmt.Sprintf("%s_%03d", protocol, i)
			o.orders[id] = &OrderState{
				OrderId:      id,
				Protocol:     protocol,
				Network:      network,
				OfferedAsset: common.AssetAmount{Amount: 1_000_000},
				IsActive:     true,
			}
		}
	}
	return o
}

// paginationTestMux serves 60 geniusyield orders from one oracle and 15
// geniusyield plus 4 other-protocol orders from a second, so pages cross
// oracle boundaries and the protocol filter has orders to exclude. The two
// oracles share order IDs on different networks.
func paginationTestMux(t *testing.T) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	api := NewMultiOracleAPI([]*Oracle{
		paginationTestOracle("mainnet", map[string]int{"geniusyield": 60}),
		paginationTestOracle(
			"preview",
			map[string]int{"geniusyield": 15, "other": 4},
		),
	})
	api.RegisterHandlers(mux)
	t.Cleanup(api.Stop)
	return mux
}

func getOrders(t *testing.T, mux *http.ServeMux, query url.Values) (int, []byte) {
	t.Helper()
	rr := httptest.NewRecorder()
	mux.ServeHTTP(
		rr,
		httptest.NewRequest(
			http.MethodGet,
			"/api/v1/orders?"+query.Encode(),
			nil,
		),
	)
	return rr.Code, rr.Body.Bytes()
}

// walkOrders follows nextCursor until it is absent and returns every order
// key seen, failing on any order listed twice.
func walkOrders(
	t *testing.T,
	mux *http.ServeMux,
	protocol string,
	limit int,
) []string {
	t.Helper()
	seen := map[string]bool{}
	var keys []string
	cursor := ""
	for page := 0; ; page++ {
		if page > 100 {
			t.Fatal("pagination did not terminate")
		}
		query := url.Values{"limit": {fmt.Sprint(limit)}}
		if protocol != "" {
			query.Set("protocol", protocol)
		}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		code, body := getOrders(t, mux, query)
		if code != http.StatusOK {
			t.Fatalf("page %d status = %d: %s", page, code, body)
		}
		var resp orderPage
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if resp.Count != len(resp.Orders) || resp.Count > limit {
			t.Fatalf(
				"page %d count = %d with %d orders, limit %d",
				page, resp.Count, len(resp.Orders), limit,
			)
		}
		if page > 0 && resp.Count == 0 {
			t.Fatalf("page %d is empty after a nextCursor", page)
		}
		for _, order := range resp.Orders {
			key := order.Network + "/" + order.OrderId
			if seen[key] {
				t.Fatalf("order %s listed twice", key)
			}
			seen[key] = true
			keys = append(keys, key)
		}
		if resp.NextCursor == "" {
			return keys
		}
		if resp.Count != limit {
			t.Fatalf("page %d is short (%d) but has a nextCursor", page, resp.Count)
		}
		cursor = resp.NextCursor
	}
}

func TestOrderAPIPagesEveryOrderExactlyOnce(t *testing.T) {
	t.Parallel()

	mux := paginationTestMux(t)

	all := walkOrders(t, mux, "", 7)
	if len(all) != 60+15+4 {
		t.Fatalf("unfiltered walk listed %d orders, want 79", len(all))
	}

	filtered := walkOrders(t, mux, "geniusyield", 7)
	if len(filtered) != 60+15 {
		t.Fatalf("filtered walk listed %d orders, want 75", len(filtered))
	}
	for _, key := range filtered {
		if strings.Contains(key, "/other_") {
			t.Fatalf("protocol filter returned %s", key)
		}
	}

	// A limit that divides the total exactly must end without an empty page.
	if got := walkOrders(t, mux, "geniusyield", 25); len(got) != 75 {
		t.Fatalf("exact-multiple walk listed %d orders, want 75", len(got))
	}
}

func TestOrderAPIDefaultAndMaximumLimit(t *testing.T) {
	t.Parallel()

	mux := paginationTestMux(t)

	code, body := getOrders(t, mux, url.Values{})
	if code != http.StatusOK {
		t.Fatalf("default page status = %d: %s", code, body)
	}
	var page orderPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if page.Count != 50 || page.NextCursor == "" {
		t.Fatalf("default page count = %d, nextCursor %q; want 50 and a cursor", page.Count, page.NextCursor)
	}

	code, body = getOrders(t, mux, url.Values{"limit": {"200"}})
	if code != http.StatusOK {
		t.Fatalf("limit=200 status = %d: %s", code, body)
	}
	page = orderPage{}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if page.Count != 79 || page.NextCursor != "" {
		t.Fatalf("limit=200 count = %d, nextCursor %q; want 79 and none", page.Count, page.NextCursor)
	}
}

func TestOrderAPIRejectsInvalidLimitAndCursor(t *testing.T) {
	t.Parallel()

	mux := paginationTestMux(t)

	for _, limit := range []string{"0", "-1", "201", "abc", "1.5"} {
		code, body := getOrders(t, mux, url.Values{"limit": {limit}})
		var resp apiError
		_ = json.Unmarshal(body, &resp)
		if code != http.StatusBadRequest || resp.Code != "invalid_limit" {
			t.Errorf("limit=%s: status %d code %q, want 400 invalid_limit", limit, code, resp.Code)
		}
	}

	code, body := getOrders(t, mux, url.Values{"protocol": {"geniusyield"}, "limit": {"5"}})
	if code != http.StatusOK {
		t.Fatalf("first page status = %d: %s", code, body)
	}
	var first orderPage
	if err := json.Unmarshal(body, &first); err != nil {
		t.Fatal(err)
	}
	if first.NextCursor == "" {
		t.Fatal("first filtered page has no nextCursor")
	}

	encode := func(parts ...string) string {
		return base64.RawURLEncoding.EncodeToString(
			[]byte(strings.Join(parts, "\x00")),
		)
	}
	cursors := map[string]url.Values{
		"not base64":         {"cursor": {"!!!"}},
		"too long":           {"cursor": {encode("", "geniusyield", "mainnet", strings.Repeat("x", 600), "0")}},
		"wrong field count":  {"cursor": {encode("", "geniusyield", "mainnet", "id")}},
		"empty protocol":     {"cursor": {encode("", "", "mainnet", "id", "0")}},
		"empty order id":     {"cursor": {encode("", "geniusyield", "mainnet", "", "0")}},
		"bad oracle index":   {"cursor": {encode("", "geniusyield", "mainnet", "id", "x")}},
		"negative index":     {"cursor": {encode("", "geniusyield", "mainnet", "id", "-1")}},
		"filter dropped":     {"cursor": {first.NextCursor}},
		"filter changed":     {"cursor": {first.NextCursor}, "protocol": {"other"}},
		"key outside filter": {"cursor": {encode("other", "geniusyield", "mainnet", "id", "0")}, "protocol": {"other"}},
	}
	for name, query := range cursors {
		code, body := getOrders(t, mux, query)
		var resp apiError
		_ = json.Unmarshal(body, &resp)
		if code != http.StatusBadRequest || resp.Code != "invalid_cursor" {
			t.Errorf("%s: status %d code %q, want 400 invalid_cursor", name, code, resp.Code)
		}
	}
}
