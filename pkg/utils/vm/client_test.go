// Copyright 2026 The Lattice Authors, Inc.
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

package vm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClient_QueryAndQueryRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/query":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"up","node_id":"n1"},"value":[1700000000,"42.5"]}]}}`))
		case "/api/v1/query_range":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"node_id":"n1"},"values":[[1700000000,"1.5"],[1700000060,"2.5"]]}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	val, err := QuerySingleValue(context.Background(), c, "up")
	if err != nil || val != 42.5 {
		t.Fatalf("QuerySingleValue = (%v, %v), want (42.5, nil)", val, err)
	}

	raw, _, err := c.QueryRange(context.Background(), "up", Range{
		Start: time.Unix(1700000000, 0),
		End:   time.Unix(1700000060, 0),
		Step:  time.Minute,
	})
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	mat, ok := raw.(Matrix)
	if !ok || len(mat) != 1 || len(mat[0].Values) != 2 {
		t.Fatalf("unexpected matrix: %#v", raw)
	}
	if mat[0].Values[1].Value != 2.5 || mat[0].Values[1].Timestamp.Unix() != 1700000060 {
		t.Fatalf("unexpected second point: %+v", mat[0].Values[1])
	}
}
