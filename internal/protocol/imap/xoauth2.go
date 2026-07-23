package imapclient

import (
	"errors"
	"github.com/emersion/go-sasl"
)

type xoauth2Client struct{ email, token string }

func (c *xoauth2Client) Start() (string, []byte, error) {
	return "XOAUTH2", []byte("user=" + c.email + "\x01auth=Bearer " + c.token + "\x01\x01"), nil
}

func (c *xoauth2Client) Next(challenge []byte) ([]byte, error) {
	return nil, errors.New("unexpected XOAUTH2 server challenge")
}

var _ sasl.Client = (*xoauth2Client)(nil)
