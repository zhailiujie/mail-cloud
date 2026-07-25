package imapclient

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	maxAttachmentBytes     int64 = 25 << 20
	maxAttachmentWireBytes       = maxAttachmentBytes*4/3 + 4096
)

// ErrAttachmentTooLarge is returned when an attachment exceeds the on-demand
// download limit. Attachments are never persisted locally.
var ErrAttachmentTooLarge = errors.New("attachment exceeds 25 MB limit")

// AttachmentInfo identifies one downloadable MIME part.
type AttachmentInfo struct {
	Part         string `json:"part"`
	Filename     string `json:"filename"`
	ContentType  string `json:"content_type"`
	Size         int64  `json:"size"`
	Downloadable bool   `json:"downloadable"`

	path     []int
	encoding string
	wireSize int64
}

// ListAttachments reads BODYSTRUCTURE only; attachment bytes are not fetched.
func ListAttachments(conn AccountConn, folder string, uidValidity, uid uint32) ([]AttachmentInfo, error) {
	c, err := openSelectedMailbox(conn, folder, uidValidity)
	if err != nil {
		return nil, err
	}
	defer closeSelectedMailbox(c)

	structure, err := fetchBodyStructure(c, uid)
	if err != nil {
		return nil, err
	}
	return attachmentInfos(structure), nil
}

// DownloadAttachment fetches and decodes one attachment MIME part on demand.
func DownloadAttachment(conn AccountConn, folder string, uidValidity, uid uint32, partID string) (AttachmentInfo, []byte, error) {
	wanted, err := parsePartID(partID)
	if err != nil {
		return AttachmentInfo{}, nil, err
	}
	c, err := openSelectedMailbox(conn, folder, uidValidity)
	if err != nil {
		return AttachmentInfo{}, nil, err
	}
	defer closeSelectedMailbox(c)

	structure, err := fetchBodyStructure(c, uid)
	if err != nil {
		return AttachmentInfo{}, nil, err
	}
	var info *AttachmentInfo
	for _, candidate := range attachmentInfos(structure) {
		if samePart(candidate.path, wanted) {
			copy := candidate
			info = &copy
			break
		}
	}
	if info == nil {
		return AttachmentInfo{}, nil, fmt.Errorf("attachment part %q not found", partID)
	}
	if info.wireSize > maxAttachmentWireBytes {
		return *info, nil, ErrAttachmentTooLarge
	}

	section := &imap.FetchItemBodySection{
		Part:    wanted,
		Peek:    true,
		Partial: &imap.SectionPartial{Offset: 0, Size: maxAttachmentWireBytes + 1},
	}
	set := imap.UIDSetNum(imap.UID(uid))
	messages, err := c.Fetch(set, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return *info, nil, fmt.Errorf("fetch attachment: %w", err)
	}
	if len(messages) != 1 {
		return *info, nil, errors.New("message no longer exists on server")
	}
	raw := messages[0].FindBodySection(section)
	if raw == nil {
		return *info, nil, errors.New("attachment body is missing")
	}
	if int64(len(raw)) > maxAttachmentWireBytes {
		return *info, nil, ErrAttachmentTooLarge
	}
	decoded, err := decodeAttachment(raw, info.encoding)
	if err != nil {
		return *info, nil, fmt.Errorf("decode attachment: %w", err)
	}
	if int64(len(decoded)) > maxAttachmentBytes {
		return *info, nil, ErrAttachmentTooLarge
	}
	info.Size = int64(len(decoded))
	return *info, decoded, nil
}

func openSelectedMailbox(conn AccountConn, folder string, uidValidity uint32) (*imapclient.Client, error) {
	if folder == "" {
		folder = "INBOX"
	}
	c, err := dial(conn)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*imapclient.Client, error) {
		_ = c.Close()
		return nil, err
	}
	if err := c.WaitGreeting(); err != nil {
		return fail(fmt.Errorf("greeting: %w", err))
	}
	if err := authenticate(c, conn); err != nil {
		return fail(fmt.Errorf("auth: %w", err))
	}
	selected, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return fail(fmt.Errorf("select: %w", err))
	}
	if uidValidity != 0 && selected.UIDValidity != uidValidity {
		return fail(errors.New("mailbox changed; attachment can no longer be matched safely"))
	}
	return c, nil
}

func closeSelectedMailbox(c *imapclient.Client) {
	if c == nil {
		return
	}
	_ = c.Logout().Wait()
	_ = c.Close()
}

func fetchBodyStructure(c *imapclient.Client, uid uint32) (imap.BodyStructure, error) {
	if uid == 0 {
		return nil, errors.New("invalid message UID")
	}
	set := imap.UIDSetNum(imap.UID(uid))
	messages, err := c.Fetch(set, &imap.FetchOptions{
		UID:           true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch attachment list: %w", err)
	}
	if len(messages) != 1 || messages[0].BodyStructure == nil {
		return nil, errors.New("message no longer exists on server")
	}
	return messages[0].BodyStructure, nil
}

func attachmentInfos(structure imap.BodyStructure) []AttachmentInfo {
	var out []AttachmentInfo
	if structure == nil {
		return out
	}
	structure.Walk(func(path []int, part imap.BodyStructure) bool {
		single, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		filename := strings.TrimSpace(single.Filename())
		disposition := single.Disposition()
		isAttachment := disposition != nil && strings.EqualFold(disposition.Value, "attachment")
		if filename == "" && !isAttachment {
			return true
		}
		if filename == "" {
			filename = "attachment-" + formatPartID(path)
		}
		size := int64(single.Size)
		if strings.EqualFold(single.Encoding, "base64") {
			size = size * 3 / 4
		}
		out = append(out, AttachmentInfo{
			Part:         formatPartID(path),
			Filename:     filename,
			ContentType:  single.MediaType(),
			Size:         size,
			Downloadable: int64(single.Size) <= maxAttachmentWireBytes && size <= maxAttachmentBytes,
			path:         append([]int(nil), path...),
			encoding:     single.Encoding,
			wireSize:     int64(single.Size),
		})
		return true
	})
	return out
}

func parsePartID(partID string) ([]int, error) {
	parts := strings.Split(strings.TrimSpace(partID), ".")
	if len(parts) == 0 || len(parts) > 16 {
		return nil, errors.New("invalid attachment part")
	}
	path := make([]int, len(parts))
	for i, raw := range parts {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 10000 {
			return nil, errors.New("invalid attachment part")
		}
		path[i] = n
	}
	return path, nil
}

func formatPartID(path []int) string {
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

func samePart(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func decodeAttachment(raw []byte, encoding string) ([]byte, error) {
	var reader io.Reader = bytes.NewReader(raw)
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, reader)
	case "quoted-printable":
		reader = quotedprintable.NewReader(reader)
	case "", "7bit", "8bit", "binary":
	default:
		return nil, fmt.Errorf("unsupported transfer encoding %q", encoding)
	}
	decoded, err := io.ReadAll(io.LimitReader(reader, maxAttachmentBytes+1))
	if err != nil {
		return nil, err
	}
	return decoded, nil
}
