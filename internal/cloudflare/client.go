package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
)

const baseURL = "https://api.cloudflare.com/client/v4"

var ErrRecordOwner = errors.New("cloudflare: record belongs to another owner")
var ErrAccessDenied = errors.New("cloudflare: access denied")

type Client struct {
	apiToken    string
	recordOwner string
	zoneID      string
	http        *http.Client
}

type DNSRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment,omitempty"`
}

type createRecordRequest struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment,omitempty"`
}

type apiResponse[T any] struct {
	Success bool       `json:"success"`
	Errors  []apiError `json:"errors"`
	Result  T          `json:"result"`
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func New(apiToken, zoneID string) *Client {
	dialer := &net.Dialer{}
	return &Client{
		apiToken: apiToken,
		zoneID:   zoneID,
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
					return dialer.DialContext(ctx, "tcp4", addr)
				},
			},
		},
	}
}

// ForRecordOwner prevents adopting another record when a create succeeded
// but its response or the subsequent database commit was lost.
func (c Client) ForRecordOwner(owner string) *Client {
	c.recordOwner = owner
	return &c
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+c.apiToken)
	req.Header.Set("Content-Type", "application/json")
	return c.http.Do(req)
}

func decodeResponse[T any](resp *http.Response, result *apiResponse[T]) error {
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return ErrAccessDenied
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return err
	}
	return cfError(result.Success, result.Errors)
}

// VerifyZone checks that the API token can read the configured zone.
func (c *Client) VerifyZone(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/zones/%s", baseURL, c.zoneID), nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var result apiResponse[json.RawMessage]
	return decodeResponse(resp, &result)
}

// CreateARecord creates a proxied A record and returns its Cloudflare record ID.
func (c *Client) CreateARecord(ctx context.Context, name, ip string) (string, error) {
	body, err := json.Marshal(createRecordRequest{
		Type:    "A",
		Name:    name,
		Content: ip,
		TTL:     1, // 1 = automatic
		Proxied: true,
		Comment: c.recordOwner,
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/zones/%s/dns_records", baseURL, c.zoneID),
		bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result apiResponse[DNSRecord]
	if err := decodeResponse(resp, &result); err != nil {
		return "", err
	}
	return result.Result.ID, nil
}

// EnsureARecord returns an existing matching record or creates it. Pool builds
// use this instead of a blind create so a process crash after Cloudflare
// accepts the record but before its ID reaches PostgreSQL is recoverable.
func (c *Client) EnsureARecord(ctx context.Context, name, ip string) (string, error) {
	id, err := c.FindARecord(ctx, name, ip)
	if err != nil || id != "" {
		return id, err
	}
	return c.CreateARecord(ctx, name, ip)
}

// FindARecord checks ownership before removing a managed record. An empty ID means absent.
func (c *Client) FindARecord(ctx context.Context, name, ip string) (string, error) {
	endpoint, err := url.Parse(fmt.Sprintf("%s/zones/%s/dns_records", baseURL, c.zoneID))
	if err != nil {
		return "", err
	}
	query := endpoint.Query()
	query.Set("type", "A")
	query.Set("name", name)
	endpoint.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result apiResponse[[]DNSRecord]
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if err := cfError(result.Success, result.Errors); err != nil {
		return "", err
	}
	if len(result.Result) > 1 {
		return "", fmt.Errorf("cloudflare: multiple A records exist for %s", name)
	}
	if len(result.Result) == 1 {
		record := result.Result[0]
		if c.recordOwner != "" && record.Comment != c.recordOwner {
			return "", ErrRecordOwner
		}
		if record.Name != name || record.Type != "A" || record.ID == "" || record.Content != ip || !record.Proxied {
			return "", fmt.Errorf("cloudflare: A record for %s has unexpected target or proxy mode", name)
		}
		return record.ID, nil
	}
	return "", nil
}

// DeleteRecord removes the DNS record with the given Cloudflare record ID.
// Returns nil if the record does not exist (idempotent).
func (c *Client) DeleteRecord(ctx context.Context, recordID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		fmt.Sprintf("%s/zones/%s/dns_records/%s", baseURL, c.zoneID, recordID), nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil
	}

	var result apiResponse[json.RawMessage]
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	// Cloudflare error 81044 = "DNS record does not exist" — treat as success.
	if !result.Success && len(result.Errors) > 0 && result.Errors[0].Code == 81044 {
		return nil
	}
	return cfError(result.Success, result.Errors)
}

func cfError(success bool, errs []apiError) error {
	if success {
		return nil
	}
	if len(errs) > 0 {
		return fmt.Errorf("cloudflare: %s (code %d)", errs[0].Message, errs[0].Code)
	}
	return errors.New("cloudflare: unknown error")
}
