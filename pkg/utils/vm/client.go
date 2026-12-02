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
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Timestamp represents a Prometheus/VictoriaMetrics timestamp in milliseconds.
type Timestamp int64

// Unix returns the timestamp in whole seconds.
func (t Timestamp) Unix() int64 { return int64(t) / 1000 }

// Time converts the timestamp to a time.Time.
func (t Timestamp) Time() time.Time { return time.UnixMilli(int64(t)) }

// Value is the result of a PromQL query (Vector or Matrix).
type Value any

// Sample is a single instant-query sample.
type Sample struct {
	Metric    map[string]string
	Timestamp Timestamp
	Value     float64
}

// Vector is a list of instant-query samples.
type Vector []*Sample

// SamplePair is a single (timestamp, value) point in a range-query series.
type SamplePair struct {
	Timestamp Timestamp
	Value     float64
}

// SampleStream is a single time series returned by a range query.
type SampleStream struct {
	Metric map[string]string
	Values []SamplePair
}

// Matrix is a list of time series returned by a range query.
type Matrix []*SampleStream

// Range specifies the window and step for a PromQL range query.
type Range struct {
	Start time.Time
	End   time.Time
	Step  time.Duration
}

// Client is a lightweight stdlib HTTP client for the Prometheus / VictoriaMetrics
// PromQL HTTP API (/api/v1/query and /api/v1/query_range).
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// NewClient constructs a PromQL HTTP client targeting address (e.g. "http://localhost:8428").
func NewClient(address string) (*Client, error) {
	if strings.TrimSpace(address) == "" {
		return nil, fmt.Errorf("vm client: empty address")
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("vm client: invalid address %q", address)
	}
	return &Client{
		baseURL: strings.TrimRight(address, "/"),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}, nil
}

type apiResponse struct {
	Status    string   `json:"status"`
	ErrorType string   `json:"errorType,omitempty"`
	Error     string   `json:"error,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

// Query executes a PromQL instant query against /api/v1/query.
func (c *Client) Query(ctx context.Context, query string, ts time.Time) (Value, []string, error) {
	params := url.Values{}
	params.Set("query", query)
	if !ts.IsZero() {
		params.Set("time", strconv.FormatFloat(float64(ts.UnixNano())/1e9, 'f', -1, 64))
	}
	return c.doQuery(ctx, "/api/v1/query", params)
}

// QueryRange executes a PromQL range query against /api/v1/query_range.
func (c *Client) QueryRange(ctx context.Context, query string, r Range) (Value, []string, error) {
	params := url.Values{}
	params.Set("query", query)
	params.Set("start", strconv.FormatFloat(float64(r.Start.UnixNano())/1e9, 'f', -1, 64))
	params.Set("end", strconv.FormatFloat(float64(r.End.UnixNano())/1e9, 'f', -1, 64))
	stepSec := r.Step.Seconds()
	if stepSec <= 0 {
		stepSec = 60
	}
	params.Set("step", strconv.FormatFloat(stepSec, 'f', -1, 64))
	return c.doQuery(ctx, "/api/v1/query_range", params)
}

func (c *Client) doQuery(ctx context.Context, path string, params url.Values) (Value, []string, error) {
	reqURL := c.baseURL + path + "?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	var body apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, nil, fmt.Errorf("vm decode response (status %d): %w", resp.StatusCode, err)
	}
	if body.Status != "success" {
		return nil, body.Warnings, fmt.Errorf("vm api error (%s): %s", body.ErrorType, body.Error)
	}

	switch body.Data.ResultType {
	case "vector":
		var raw []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		if err := json.Unmarshal(body.Data.Result, &raw); err != nil {
			return nil, body.Warnings, fmt.Errorf("vm decode vector: %w", err)
		}
		vec := make(Vector, 0, len(raw))
		for _, item := range raw {
			ts, val, err := parsePair(item.Value)
			if err != nil {
				continue
			}
			vec = append(vec, &Sample{Metric: item.Metric, Timestamp: ts, Value: val})
		}
		return vec, body.Warnings, nil

	case "matrix":
		var raw []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
		}
		if err := json.Unmarshal(body.Data.Result, &raw); err != nil {
			return nil, body.Warnings, fmt.Errorf("vm decode matrix: %w", err)
		}
		mat := make(Matrix, 0, len(raw))
		for _, item := range raw {
			pairs := make([]SamplePair, 0, len(item.Values))
			for _, p := range item.Values {
				ts, val, err := parsePair(p)
				if err != nil {
					continue
				}
				pairs = append(pairs, SamplePair{Timestamp: ts, Value: val})
			}
			mat = append(mat, &SampleStream{Metric: item.Metric, Values: pairs})
		}
		return mat, body.Warnings, nil

	case "scalar":
		var pair [2]any
		if err := json.Unmarshal(body.Data.Result, &pair); err != nil {
			return nil, body.Warnings, fmt.Errorf("vm decode scalar: %w", err)
		}
		ts, val, err := parsePair(pair)
		if err != nil {
			return Vector{}, body.Warnings, nil
		}
		return Vector{&Sample{Timestamp: ts, Value: val}}, body.Warnings, nil

	default:
		return Vector{}, body.Warnings, nil
	}
}

func parsePair(pair [2]any) (Timestamp, float64, error) {
	tsFloat, ok := pair[0].(float64)
	if !ok {
		return 0, 0, fmt.Errorf("invalid timestamp type %T", pair[0])
	}
	var val float64
	switch v := pair[1].(type) {
	case string:
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, 0, err
		}
		val = parsed
	case float64:
		val = v
	default:
		return 0, 0, fmt.Errorf("invalid value type %T", pair[1])
	}
	return Timestamp(tsFloat * 1000), val, nil
}
