// Package warehouse is HR's line to the store (iag-warehouse): what can be
// issued to a person, the handing-over, and returns. HR keeps who holds what;
// the store keeps the stock and the asset register.
package warehouse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Authorizer adds the service's bearer token (serviceauth.Client).
type Authorizer interface {
	AuthorizeRequest(ctx context.Context, req *http.Request) error
}

// ErrNotConnected is a deployment with no UPSTREAM_WAREHOUSE (or no service
// secret): HR cannot issue from inventory until it is set.
var ErrNotConnected = errors.New("inventory is not connected to HR yet")

// Refusal is the store saying no in words ("LT-014 is already out with Ann").
type Refusal struct {
	Status  int
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Unavailable is the store not answering, or answering with a server fault.
type Unavailable struct{ Err error }

func (u *Unavailable) Error() string { return "the store did not answer: " + u.Err.Error() }
func (u *Unavailable) Unwrap() error { return u.Err }

type Client struct {
	base string
	auth Authorizer
	http *http.Client
}

// New is nil-safe to use: a client with no base URL answers ErrNotConnected.
func New(baseURL string, auth Authorizer) *Client {
	return &Client{base: strings.TrimRight(strings.TrimSpace(baseURL), "/"), auth: auth, http: &http.Client{Timeout: 20 * time.Second}}
}

func (c *Client) Connected() bool { return c != nil && c.base != "" && c.auth != nil }

type Asset struct {
	Tag       string  `json:"tag"`
	SerialNo  *string `json:"serial_no"`
	SKU       string  `json:"sku"`
	Name      string  `json:"name"`
	Class     string  `json:"material_class"`
	Bin       string  `json:"bin"`
	Condition string  `json:"condition"`
}

type Stock struct {
	SKU       string  `json:"sku"`
	Name      string  `json:"name"`
	UOM       string  `json:"uom"`
	Class     string  `json:"material_class"`
	Available float64 `json:"available"`
}

type Catalogue struct {
	Assets []Asset `json:"assets"`
	Stock  []Stock `json:"stock"`
}

// Catalogue is what can be issued to someone in department: assets in a bin,
// and counted stock that department (or General) holds.
func (c *Client) Catalogue(ctx context.Context, department string) (Catalogue, error) {
	var out Catalogue
	err := c.do(ctx, http.MethodGet, "/api/v1/staff-issue/catalogue?department="+url.QueryEscape(department), nil, "", &out)
	return out, err
}

type StockLine struct {
	SKU string  `json:"sku"`
	Qty float64 `json:"qty"`
}

type IssueRequest struct {
	EmployeeNo string      `json:"employee_no"`
	Name       string      `json:"name"`
	Department string      `json:"department"`
	IssuedBy   string      `json:"issued_by"`
	Notes      string      `json:"notes"`
	Assets     []string    `json:"assets"`
	Stock      []StockLine `json:"stock"`
}

type IssuedStock struct {
	SKU  string  `json:"sku"`
	Name string  `json:"name"`
	UOM  string  `json:"uom"`
	Qty  float64 `json:"qty"`
}

type IssueResult struct {
	Assets  []Asset       `json:"assets"`
	IssueNo string        `json:"issue_no"`
	Stock   []IssuedStock `json:"stock"`
}

// Issue hands the assets and stock to one person. key makes a retry of the
// same handing-over safe (the store answers the first result again).
func (c *Client) Issue(ctx context.Context, req IssueRequest, key string) (IssueResult, error) {
	var out IssueResult
	err := c.do(ctx, http.MethodPost, "/api/v1/staff-issue", req, key, &out)
	return out, err
}

// Return puts an asset back in the bin it was checked out from.
func (c *Client) Return(ctx context.Context, tag, key string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/assets/"+url.PathEscape(tag)+"/check-in", map[string]any{}, key, nil)
}

func (c *Client) do(ctx context.Context, method, path string, body any, key string, out any) error {
	if !c.Connected() {
		return ErrNotConnected
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if err := c.auth.AuthorizeRequest(ctx, req); err != nil {
		return &Unavailable{Err: fmt.Errorf("service sign-in: %w", err)}
	}
	res, err := c.http.Do(req)
	if err != nil {
		return &Unavailable{Err: err}
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode >= 500 || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return &Unavailable{Err: fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, strings.TrimSpace(string(raw)))}
	}
	if res.StatusCode >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = fmt.Sprintf("the store refused it (%d)", res.StatusCode)
		}
		return &Refusal{Status: res.StatusCode, Message: e.Error}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}
