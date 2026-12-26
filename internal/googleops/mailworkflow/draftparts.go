package mailworkflow

import (
	"bytes"
	"encoding/base64"
	"io"
	"maps"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html/charset"

	"github.com/steipete/gogcli/internal/mailcompose"
)

const maxDraftPartDepth = 20

// Mail programs read unusual messages differently. A review that shows one
// reading would not show what every recipient gets, so only the plain structure
// of ordinary drafts is accepted and everything else is refused.
var (
	addressHeaders     = []string{"From", "To", "Cc", "Bcc", "Reply-To"}
	singleDraftHeaders = append([]string{"Subject", "Content-Type", "Content-Disposition", "Content-Transfer-Encoding"}, addressHeaders...)
	encodedName        = regexp.MustCompile(`(?i)name\*`)
	twoFilenames       = regexp.MustCompile(`(?i)(file)?name\*[^;]*;.*name=|name=.*;\s*(file)?name\*`)
)

// draftContent holds everything the review shows. The send builds it too, so a
// draft that cannot be shown cannot be sent.
type draftContent struct {
	addresses   map[string][]mailcompose.Address
	subject     string
	headers     []DraftHeader
	bodies      []DraftBody
	attachments []DraftAttachment
}

func unreviewable(reason string) error {
	return invalid("draft cannot be shown completely, so it cannot be reviewed or sent here: " + reason)
}

func parseDraft(raw []byte) (draftContent, error) {
	if bytes.Contains(bytes.ReplaceAll(raw, []byte("\r\n"), nil), []byte("\r")) || bytes.IndexByte(raw, 0) >= 0 {
		return draftContent{}, unreviewable("it contains stray control characters")
	}

	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return draftContent{}, unreviewable("it is not a readable email message")
	}

	body, err := io.ReadAll(message.Body)
	if err != nil {
		return draftContent{}, unreviewable("it is not a readable email message")
	}

	subject := decodeHeader(message.Header.Get("Subject"))
	// U+200D only joins emoji.
	if hidesText(strings.ReplaceAll(subject, "\u200d", "")) {
		return draftContent{}, unreviewable("the subject contains control or direction characters")
	}

	content := draftContent{
		addresses: map[string][]mailcompose.Address{},
		subject:   subject,
		headers:   []DraftHeader{},
		bodies:    []DraftBody{}, attachments: []DraftAttachment{},
	}
	if err = content.part(textproto.MIMEHeader(message.Header), body, 0); err != nil {
		return draftContent{}, err
	}

	for _, name := range addressHeaders {
		if content.addresses[name], err = draftAddresses(message.Header.Get(name)); err != nil {
			return draftContent{}, err
		}
	}

	for _, name := range slices.Sorted(maps.Keys(message.Header)) {
		if name == "Subject" || slices.Contains(addressHeaders, name) {
			continue
		}

		for _, value := range message.Header[name] {
			content.headers = append(content.headers, DraftHeader{Name: name, Value: decodeHeader(value)})
		}
	}

	return content, nil
}

func (c *draftContent) part(header textproto.MIMEHeader, body []byte, depth int) error {
	if depth > maxDraftPartDepth {
		return unreviewable("its parts are nested too deeply")
	}

	if err := checkDraftHeader(header); err != nil {
		return err
	}

	contentType, params := "text/plain", map[string]string{}

	if value := header.Get("Content-Type"); value != "" {
		var err error
		if contentType, params, err = mime.ParseMediaType(value); err != nil || !strings.Contains(contentType, "/") {
			return unreviewable("a Content-Type is not readable")
		}
	}

	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding")))
	plain := slices.Contains([]string{"", "7bit", "8bit", "binary"}, encoding)

	switch {
	case strings.HasPrefix(contentType, "message/"):
		return unreviewable("it contains another message")
	case strings.HasPrefix(contentType, "multipart/") && !plain:
		return unreviewable("a group of parts has a transfer encoding")
	case strings.HasPrefix(contentType, "multipart/"):
		return c.multipart(body, params["boundary"], depth)
	}

	filename, attached, err := draftFilename(header, params["name"])
	if err != nil {
		return err
	}

	switch {
	case plain:
	case encoding == "base64":
		body, err = io.ReadAll(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(body)))
	case encoding == "quoted-printable":
		body, err = io.ReadAll(quotedprintable.NewReader(bytes.NewReader(body)))
	default:
		return unreviewable("a part has an unknown transfer encoding")
	}

	if err != nil {
		return unreviewable("a part cannot be decoded")
	}

	text := strings.HasPrefix(contentType, "text/")
	if filename == "" && !text && !strings.HasPrefix(contentType, "image/") {
		return unreviewable("an attachment has no file name")
	}

	if text && attached && filename == "" {
		return unreviewable("a text attachment has no file name")
	}

	if text && !attached {
		shown, err := decodeDraftText(body, params["charset"])
		if err != nil {
			return err
		}

		c.bodies = append(c.bodies, DraftBody{ContentType: contentType, Text: shown})
	}

	if !text || filename != "" {
		c.attachments = append(c.attachments, DraftAttachment{Filename: filename, ContentType: contentType, SizeBytes: int64(len(body))})
	}

	return nil
}

func checkDraftHeader(header textproto.MIMEHeader) error {
	for name, values := range header {
		if strings.ContainsAny(name, " \t") || !validHeaderText(name, values) {
			return unreviewable("a header is not readable")
		}
	}

	for _, name := range singleDraftHeaders {
		if len(header[name]) > 1 {
			return unreviewable("it has more than one " + name + " header")
		}
	}

	return nil
}

func validHeaderText(name string, values []string) bool {
	return utf8.ValidString(name) && !slices.ContainsFunc(values, func(value string) bool { return !utf8.ValidString(value) })
}

func draftFilename(header textproto.MIMEHeader, typeName string) (string, bool, error) {
	disposition, filename := "", ""

	// The parser leaves out an encoded name whose character set it does not know.
	if typeName == "" && encodedName.MatchString(header.Get("Content-Type")) {
		return "", false, unreviewable("a file name is not readable")
	}

	for _, value := range []string{header.Get("Content-Type"), header.Get("Content-Disposition")} {
		if twoFilenames.MatchString(value) {
			return "", false, unreviewable("an attachment has two file names")
		}
	}

	if value := header.Get("Content-Disposition"); value != "" {
		kind, params, err := mime.ParseMediaType(value)
		if err != nil {
			return "", false, unreviewable("a Content-Disposition is not readable")
		}

		if params["filename"] == "" && encodedName.MatchString(value) {
			return "", false, unreviewable("a file name is not readable")
		}

		disposition, filename = kind, decodeHeader(params["filename"])
	}

	typeName = decodeHeader(typeName)
	if filename != "" && typeName != "" && filename != typeName {
		return "", false, unreviewable("an attachment has two file names")
	}

	if filename == "" {
		filename = typeName
	}

	if hidesText(filename) {
		return "", false, unreviewable("a file name contains control or direction characters")
	}

	return filename, disposition == "attachment", nil
}

// hidesText finds characters that make a name look like another one.
func hidesText(value string) bool {
	return strings.ContainsFunc(value, func(r rune) bool {
		return r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// multipart splits a body at its boundary lines. mime/multipart skips text
// outside the parts and does not report a missing boundary clearly.
func (c *draftContent) multipart(body []byte, boundary string, depth int) error {
	if boundary == "" {
		return unreviewable("a group of parts has no boundary")
	}

	var (
		delimiter = "--" + boundary
		current   []byte
		parts     [][]byte
		started   bool
		closed    bool
	)

	for line := range bytes.SplitAfterSeq(body, []byte("\n")) {
		text := strings.TrimRight(string(line), " \t\r\n")

		switch {
		case !closed && (text == delimiter || started && text == delimiter+"--"):
			if started {
				parts = append(parts, trimLineEnd(current))
			}

			started, closed, current = true, text != delimiter, nil
		case strings.HasPrefix(text, delimiter):
			return unreviewable("a boundary between its parts is unclear")
		case started && !closed:
			current = append(current, line...)
		case text != "":
			return unreviewable("it has text outside its parts")
		}
	}

	if !closed {
		return unreviewable("its last part is cut off")
	}

	for _, part := range parts {
		if bytes.HasPrefix(part, []byte(" ")) || bytes.HasPrefix(part, []byte("\t")) {
			return unreviewable("a part starts with a space or tab")
		}

		// A part may start with the empty line that ends its header.
		message, err := mail.ReadMessage(io.MultiReader(strings.NewReader("X-Part: 1\r\n"), bytes.NewReader(part)))
		if err != nil {
			return unreviewable("a part has no readable header")
		}

		content, err := io.ReadAll(message.Body)
		if err != nil {
			return unreviewable("a part is not readable")
		}

		if err := c.part(textproto.MIMEHeader(message.Header), content, depth+1); err != nil {
			return err
		}
	}

	return nil
}

func trimLineEnd(content []byte) []byte {
	return bytes.TrimSuffix(bytes.TrimSuffix(content, []byte("\n")), []byte("\r"))
}

func decodeDraftText(content []byte, label string) (string, error) {
	if label != "" {
		reader, err := charset.NewReaderLabel(label, bytes.NewReader(content))
		if err != nil {
			return "", unreviewable("a text has an unknown character set")
		}

		if content, err = io.ReadAll(reader); err != nil {
			return "", unreviewable("a text cannot be decoded")
		}
	}

	// U+FFFD stands for a character that could not be decoded.
	if !utf8.Valid(content) || bytes.ContainsRune(content, utf8.RuneError) {
		return "", unreviewable("a text cannot be decoded")
	}

	return string(content), nil
}

// draftAddresses keeps names and addresses apart, so a display name cannot look
// like another recipient.
func draftAddresses(value string) ([]mailcompose.Address, error) {
	out := []mailcompose.Address{}
	if blank(value) {
		return out, nil
	}

	parser := mail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: charset.NewReaderLabel}}

	parsed, err := parser.ParseList(value)
	if err != nil {
		return nil, unreviewable("an address is not readable")
	}

	for _, address := range parsed {
		if hidesText(address.Name) || hidesText(address.Address) {
			return nil, unreviewable("an address contains control or direction characters")
		}

		out = append(out, mailcompose.Address{Name: address.Name, Email: address.Address})
	}

	return out, nil
}
