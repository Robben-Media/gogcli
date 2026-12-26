package mailworkflow

import (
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
)

const maxDraftPartDepth = 20

var errDraftParts = errors.New("draft parts are not readable")

// draftAttachments lists every part an approver would not see as the message
// text. An unreadable structure is an error, never a shorter list.
func draftAttachments(message *mail.Message) ([]DraftAttachment, error) {
	walk := draftPartWalk{bodies: map[string]bool{}, found: []DraftAttachment{}}
	if err := walk.part(textproto.MIMEHeader(message.Header), message.Body, 0); err != nil {
		return nil, err
	}

	return walk.found, nil
}

type draftPartWalk struct {
	bodies map[string]bool
	found  []DraftAttachment
}

func (w *draftPartWalk) part(header textproto.MIMEHeader, body io.Reader, depth int) error {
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

	if (contentType == "text/plain" || contentType == "text/html") && filename == "" && disposition != "attachment" && !w.bodies[contentType] {
		w.bodies[contentType] = true

		// Reading to the end finds a message that is cut off.
		if _, err := io.Copy(io.Discard, body); err != nil {
			return fmt.Errorf("read text: %w", err)
		}

		return nil
	}

	switch strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding"))) {
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	}

	size, err := io.Copy(io.Discard, body)
	if err != nil {
		return fmt.Errorf("read part: %w", err)
	}

	w.found = append(w.found, DraftAttachment{Filename: decodeHeader(filename), ContentType: contentType, SizeBytes: size})

	return nil
}

func (w *draftPartWalk) multipart(body io.Reader, boundary string, depth int) error {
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
