package mailworkflow

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

const maxDraftPartDepth = 20

var errDraftParts = errors.New("draft parts are not readable")

// draftParts collects what an approver has to see. Anything unreadable is an
// error, never a shorter list.
type draftParts struct {
	bodies      []DraftBody
	attachments []DraftAttachment
}

func readDraftParts(message *mail.Message) (draftParts, error) {
	parts := draftParts{bodies: []DraftBody{}, attachments: []DraftAttachment{}}
	if err := parts.part(textproto.MIMEHeader(message.Header), message.Body, 0); err != nil {
		return draftParts{}, err
	}

	return parts, nil
}

func (w *draftParts) part(header textproto.MIMEHeader, body io.Reader, depth int) error {
	if depth > maxDraftPartDepth {
		return errDraftParts
	}

	contentType, params := "text/plain", map[string]string{}

	if value := header.Get("Content-Type"); value != "" {
		var err error
		if contentType, params, err = mime.ParseMediaType(value); err != nil {
			return fmt.Errorf("read content type: %w", err)
		}
	}

	if strings.HasPrefix(contentType, "multipart/") {
		return w.multipart(body, params["boundary"], depth)
	}

	disposition, filename := "", params["name"]

	if value := header.Get("Content-Disposition"); value != "" {
		kind, dispositionParams, err := mime.ParseMediaType(value)
		if err != nil {
			return fmt.Errorf("read disposition: %w", err)
		}

		disposition = kind

		if dispositionParams["filename"] != "" {
			filename = dispositionParams["filename"]
		}
	}

	switch strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding"))) {
	case "", "7bit", "8bit", "binary":
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	default:
		return errDraftParts
	}

	// Reading to the end finds a message that is cut off.
	content, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("read part: %w", err)
	}

	shown := strings.HasPrefix(contentType, "text/") && disposition != "attachment"
	if shown {
		text, err := decodeDraftText(content, params["charset"])
		if err != nil {
			return err
		}

		w.bodies = append(w.bodies, DraftBody{ContentType: contentType, Text: text})
	}

	if !shown || filename != "" {
		w.attachments = append(w.attachments, DraftAttachment{Filename: decodeHeader(filename), ContentType: contentType, SizeBytes: int64(len(content))})
	}

	return nil
}

func decodeDraftText(content []byte, label string) (string, error) {
	if label != "" {
		reader, err := charset.NewReaderLabel(label, bytes.NewReader(content))
		if err != nil {
			return "", fmt.Errorf("open charset: %w", err)
		}

		if content, err = io.ReadAll(reader); err != nil {
			return "", fmt.Errorf("decode charset: %w", err)
		}
	}

	// U+FFFD stands for a character that could not be decoded.
	if !utf8.Valid(content) || bytes.ContainsRune(content, utf8.RuneError) {
		return "", errDraftParts
	}

	return string(content), nil
}

func (w *draftParts) multipart(body io.Reader, boundary string, depth int) error {
	if boundary == "" {
		return errDraftParts
	}

	reader := multipart.NewReader(body, boundary)

	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("read parts: %w", err)
		}

		if err := w.part(part.Header, part, depth+1); err != nil {
			return err
		}
	}
}
