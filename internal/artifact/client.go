package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

type Client struct {
	Origin    string
	Token     func(context.Context) (string, error)
	Transport http.RoundTripper
}

func (c *Client) request(ctx context.Context, method, path string, input, output any) error {
	if !ValidOrigin(c.Origin) || c.Token == nil {
		return ErrInvalid
	}
	token, err := c.Token(ctx)
	if err != nil {
		return ErrAuthorization
	}
	var bodyReader io.Reader
	if input != nil {
		body, err := json.Marshal(input)
		if err != nil {
			return ErrInvalid
		}
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Origin+path, bodyReader)
	if err != nil {
		return ErrInvalid
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{
		Transport:     c.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(ErrStorage, ctxErr)
		}
		return ErrStorage
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var failure struct {
			Code string `json:"code"`
		}
		if err := Decode(resp.Body, &failure, 1024); err != nil {
			return ErrStorage
		}
		for _, known := range []error{ErrInvalid, ErrIntegrity, ErrMissing, ErrStorage, ErrUnsupported, ErrConflict, ErrQuota, ErrExpired, ErrDenied, ErrAuthorization} {
			if known.Error() == failure.Code {
				return known
			}
		}
		return ErrStorage
	}
	if output == nil {
		if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, MaxManifestBytes)); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return errors.Join(ErrStorage, ctxErr)
			}
			return ErrStorage
		}
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifestBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(ErrStorage, ctxErr)
		}
		return ErrStorage
	}
	return Decode(bytes.NewReader(body), output, MaxManifestBytes)
}

func (c *Client) Reserve(ctx context.Context, r Reservation) (Upload, error) {
	var u Upload
	err := c.request(ctx, http.MethodPost, "/v1/uploads", r, &u)
	return u, err
}

func (c *Client) Objects(ctx context.Context, id string) ([]Object, error) {
	var objects []Object
	if !ValidID(id, "artifact") {
		return nil, ErrInvalid
	}
	err := c.request(ctx, http.MethodGet, "/v1/uploads/"+id+"/objects", nil, &objects)
	return objects, err
}

func (c *Client) Append(ctx context.Context, id string, p Part) (Object, error) {
	var obj Object
	if !ValidID(id, "artifact") {
		return obj, ErrInvalid
	}
	err := c.request(ctx, http.MethodPut, "/v1/uploads/"+id+"/parts", p, &obj)
	return obj, err
}

func (c *Client) Finalize(ctx context.Context, id, state string, capture *Capture) (Reference, error) {
	return c.finalize(ctx, id, state, capture, nil)
}

func (c *Client) FinalizeWithPrefix(ctx context.Context, id, state string, capture *Capture, prefix FinalizePrefix) (Reference, error) {
	return c.finalize(ctx, id, state, capture, &prefix)
}

func (c *Client) finalize(ctx context.Context, id, state string, capture *Capture, prefix *FinalizePrefix) (Reference, error) {
	var ref Reference
	if !ValidID(id, "artifact") {
		return ref, ErrInvalid
	}
	err := c.request(ctx, http.MethodPost, "/v1/uploads/"+id+"/finalize", struct {
		State   string          `json:"state"`
		Capture *Capture        `json:"capture,omitempty"`
		Prefix  *FinalizePrefix `json:"prefix,omitempty"`
	}{state, capture, prefix}, &ref)
	return ref, err
}
