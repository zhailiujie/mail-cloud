package imapclient

import (
	"errors"
	"github.com/emersion/go-sasl"
)

type xoauth2Client struct {
	email, token string
	challenged   bool
}

func (c *xoauth2Client) Start() (string, []byte, error) {
	return "XOAUTH2", []byte("user=" + c.email + "\x01auth=Bearer " + c.token + "\x01\x01"), nil
}

func (c *xoauth2Client) Next(challenge []byte) ([]byte, error) {
	// On failure the server sends a base64 JSON error as a challenge; the
	// protocol expects an empty client response, after which the server
	// returns a tagged NO carrying the real diagnostic (e.g. invalid_grant).
	// Aborting here would surface "unexpected challenge" instead.
	if !c.challenged {
		c.challenged = true
		return []byte{}, nil
	}
	return nil, errors.New("unexpected XOAUTH2 server challenge")
}

var _ sasl.Client = (*xoauth2Client)(nil)
