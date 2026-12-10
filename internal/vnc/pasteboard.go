package vnc

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// macOS Screen Sharing ignores the RFB clipboard messages (ClientCutText and
// ServerCutText) in both directions, even after accepting the Extended
// Clipboard pseudo-encoding. It shares the pasteboard through messages of its
// own instead, which it also accepts on a plain RFB 3.8 session:
//
//   - ViewerInfo (client, 0x21) lists, among other things, the server messages
//     the viewer handles. Without MiscStatus in it the Mac never says that its
//     pasteboard changed.
//   - AutoPasteboard (client, 0x15) starts those notifications.
//   - MiscStatus (server, 0x14) reports events; command 2 means the pasteboard
//     changed.
//   - FetchPasteboard (client, 0x0b) asks for the pasteboard, either whole or
//     as promises: the flavour names without their data.
//   - Pasteboard (both ways, 0x1f) carries a zlib-compressed archive of the
//     pasteboard's flavours. Sent by the client it replaces the Mac's
//     pasteboard.
//
// Apple documents none of this. The layouts below were measured against
// macOS 13 Screen Sharing; the bridge turns them into plain text for the app,
// because noVNC's own clipboard path carries only ISO 8859-1.

// Apple message types.
const (
	msgAppleViewerInfo      = 0x21
	msgAppleAutoPasteboard  = 0x15
	msgAppleFetchPasteboard = 0x0b
	msgAppleMiscStatus      = 0x14
	msgApplePasteboard      = 0x1f
)

const (
	// appleStatusPasteboardChanged is the MiscStatus command sent when the
	// Mac's pasteboard changes.
	appleStatusPasteboardChanged = 2
	// applePasteboardHeaderLength is the size of a Pasteboard message before
	// its archive, type byte included.
	applePasteboardHeaderLength = 16
	// applePromisesFlag marks a fetch for promises only, and a Pasteboard
	// message holding promises.
	applePromisesFlag = 1
	// maxPasteboardArchive bounds the compressed archive the bridge reads. A
	// larger one, a big picture for example, is skipped.
	maxPasteboardArchive = 64 << 20
	// maxPasteboardFlavours bounds the flavours and tags of one archive, so a
	// server cannot make the bridge loop over counts it makes up.
	maxPasteboardFlavours = 1024
	// appleTextFlavour is the pasteboard flavour of UTF-8 text.
	appleTextFlavour = "public.utf8-plain-text"
)

// appleViewerInfo says the viewer handles MiscStatus and nothing else of
// Apple's. The application and system versions stay zero: the Mac reads keys
// the same with or without this message.
func appleViewerInfo() []byte {
	const length = 66
	msg := make([]byte, length)
	msg[0] = msgAppleViewerInfo
	binary.BigEndian.PutUint16(msg[2:], length-4)
	// The handled server message types follow as a 32-byte bitmap from
	// offset 34, the first type in the top bit of the first byte.
	msg[34+msgAppleMiscStatus/8] = 0x80 >> (msgAppleMiscStatus % 8)
	return msg
}

// appleAutoPasteboardStart asks the Mac to report pasteboard changes.
func appleAutoPasteboardStart() []byte {
	return []byte{msgAppleAutoPasteboard, 0, 0, 1, 0, 0, 0, 0}
}

// appleFetchPasteboard asks for the Mac's pasteboard, or only for the names
// of its flavours.
func appleFetchPasteboard(promises bool) []byte {
	msg := []byte{msgAppleFetchPasteboard, 0, 0, 0, 0, 0, 0, 0}
	if promises {
		msg[1] = applePromisesFlag
	}
	return msg
}

// applePasteboardMessage builds a Pasteboard message that replaces the Mac's
// pasteboard with text.
func applePasteboardMessage(text string) ([]byte, error) {
	archive := binary.BigEndian.AppendUint32(nil, 1) // one flavour
	archive = appendCounted(archive, []byte(appleTextFlavour))
	archive = binary.BigEndian.AppendUint32(archive, 0) // reserved
	archive = binary.BigEndian.AppendUint32(archive, 0) // no tags
	archive = appendCounted(archive, []byte(text))

	var compressed bytes.Buffer
	z, err := zlib.NewWriterLevel(&compressed, zlib.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := z.Write(archive); err != nil {
		return nil, err
	}
	// Like the Mac's own, the stream ends with a sync flush: the Mac ignores
	// an archive whose stream is closed with a final block.
	if err := z.Flush(); err != nil {
		return nil, err
	}
	msg := make([]byte, applePasteboardHeaderLength, applePasteboardHeaderLength+compressed.Len())
	msg[0] = msgApplePasteboard
	binary.BigEndian.PutUint32(msg[8:], uint32(len(archive)))
	binary.BigEndian.PutUint32(msg[12:], uint32(compressed.Len()))
	return append(msg, compressed.Bytes()...), nil
}

func appendCounted(b, data []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(data)))
	return append(b, data...)
}

// pasteboardText is what a Pasteboard message says about text.
type pasteboardText struct {
	// Promised is true for promises that include text.
	Promised bool
	// Text is the UTF-8 text of a full pasteboard, if it has any.
	Text  string
	Found bool
}

// readApplePasteboard reads the rest of a Pasteboard message, whose type byte
// was read, and finds the text in it. Archives too large to look at, and
// those without text, are read and skipped.
func readApplePasteboard(r io.Reader) (pasteboardText, error) {
	header := make([]byte, applePasteboardHeaderLength-1)
	if _, err := io.ReadFull(r, header); err != nil {
		return pasteboardText{}, err
	}
	promises := header[1]&applePromisesFlag != 0
	size := int64(binary.BigEndian.Uint32(header[7:]))
	compressed := int64(binary.BigEndian.Uint32(header[11:]))
	body := io.LimitReader(r, compressed)
	// Whatever is left of the archive is skipped, so the stream stays in step.
	defer io.Copy(io.Discard, body) //nolint:errcheck // a read error shows on the next message

	if compressed > maxPasteboardArchive || size > maxPasteboardArchive {
		return pasteboardText{}, nil
	}
	z, err := zlib.NewReader(body)
	if err != nil {
		return pasteboardText{}, nil
	}
	// The Mac ends the archive with a sync flush instead of a final block, so
	// only the declared size is read.
	text, found, err := findTextFlavour(io.LimitReader(z, size), promises)
	if err != nil {
		// A malformed archive is not worth ending the session for.
		return pasteboardText{}, nil
	}
	if promises {
		return pasteboardText{Promised: found}, nil
	}
	return pasteboardText{Text: text, Found: found}, nil
}

var errBadArchive = errors.New("malformed pasteboard archive")

// findTextFlavour walks the items of an archive for the text flavour. Each item
// is a count of flavours; each flavour a counted name, a reserved word, a
// count of counted key and value tags, and its counted data, which promises
// leave empty.
func findTextFlavour(r io.Reader, promises bool) (string, bool, error) {
	for {
		var count uint32
		if err := binary.Read(r, binary.BigEndian, &count); err != nil {
			if errors.Is(err, io.EOF) {
				return "", false, nil
			}
			return "", false, err
		}
		if count > maxPasteboardFlavours {
			return "", false, errBadArchive
		}
		for range count {
			name, err := readCounted(r, len(appleTextFlavour))
			if err != nil {
				return "", false, err
			}
			if _, err := io.CopyN(io.Discard, r, 4); err != nil { // reserved
				return "", false, err
			}
			var tags uint32
			if err := binary.Read(r, binary.BigEndian, &tags); err != nil {
				return "", false, err
			}
			if tags > maxPasteboardFlavours {
				return "", false, errBadArchive
			}
			for range 2 * tags {
				if _, err := readCounted(r, 0); err != nil {
					return "", false, err
				}
			}
			isText := string(name) == appleTextFlavour
			limit := 0
			if isText {
				limit = maxCutText
			}
			data, err := readCounted(r, limit)
			if err != nil {
				return "", false, err
			}
			if !isText {
				continue
			}
			if promises {
				return "", true, nil
			}
			if !utf8.Valid(data) {
				return "", false, errBadArchive
			}
			return string(data), true, nil
		}
	}
}

// readCounted reads a length-prefixed field, returning it only when it is at
// most keep bytes long; a longer one is skipped.
func readCounted(r io.Reader, keep int) ([]byte, error) {
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	if int64(n) > int64(keep) {
		_, err := io.CopyN(io.Discard, r, int64(n))
		return nil, err
	}
	data := make([]byte, n)
	_, err := io.ReadFull(r, data)
	return data, err
}

// readAppleMiscStatus reads the rest of a MiscStatus message, whose type byte
// was read, and returns its command.
func readAppleMiscStatus(r io.Reader) (uint16, error) {
	header := make([]byte, 3)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, err
	}
	body := make([]byte, binary.BigEndian.Uint16(header[1:]))
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, err
	}
	if len(body) < 4 {
		// A shape this bridge does not know; the stream is still in step.
		return 0, nil
	}
	return binary.BigEndian.Uint16(body[2:]), nil
}

// ClipboardSync shares text between the app and the pasteboard of a Mac
// reached through macOS Screen Sharing.
type ClipboardSync struct {
	// Allowed reports the directions text may go at the moment: send to the
	// Mac, receive from it. Nil allows both.
	Allowed func() (send, receive bool)
	// Received gets the text copied on the Mac, with the session's ID.
	Received func(sessionID, text string)
}

func (c *ClipboardSync) allowed() (bool, bool) {
	if c.Allowed == nil {
		return true, true
	}
	return c.Allowed()
}

// ErrClipboardNotShared means a session does not share the clipboard through
// the app, or not in that direction at the moment.
var ErrClipboardNotShared = errors.New("this VNC session does not share the clipboard that way")

// errPasteboardNotReady means the Mac has not been told about the viewer yet.
var errPasteboardNotReady = errors.New("the VNC session has not started yet")

// pasteboardSync is the pasteboard side of one running session.
type pasteboardSync struct {
	clipboard *ClipboardSync
	sessionID string
	// write sends whole messages to the server, in turn with the client
	// relay's.
	write func([]byte) error
	// started is set once the client relay has sent the opening messages,
	// which is after the Mac's ServerInit.
	started atomic.Bool
}

func (p *pasteboardSync) receiving() bool {
	if p == nil {
		return false
	}
	_, receive := p.clipboard.allowed()
	return receive
}

// statusChanged asks for the names of the flavours on the Mac's pasteboard
// when it changed, so a picture is not fetched only to be dropped.
func (p *pasteboardSync) statusChanged(command uint16) {
	if command == appleStatusPasteboardChanged && p.receiving() {
		p.request(appleFetchPasteboard(true))
	}
}

// received fetches the whole pasteboard when its promises include text, and
// hands on the text of a whole one.
func (p *pasteboardSync) received(text pasteboardText) {
	if !p.receiving() {
		return
	}
	if text.Promised {
		p.request(appleFetchPasteboard(false))
		return
	}
	if text.Found && text.Text != "" && p.clipboard.Received != nil {
		p.clipboard.Received(p.sessionID, text.Text)
	}
}

// request sends a message without holding up the server relay, which must
// keep reading while the server takes it.
func (p *pasteboardSync) request(msg []byte) {
	go func() {
		if err := p.write(msg); err != nil {
			slog.Debug("asking the Mac for its pasteboard failed", "session", p.sessionID, "error", err)
		}
	}()
}

// send replaces the Mac's pasteboard with text.
func (p *pasteboardSync) send(text string) error {
	if send, _ := p.clipboard.allowed(); !send {
		return ErrClipboardNotShared
	}
	if !p.started.Load() {
		return errPasteboardNotReady
	}
	if len(text) > maxCutText {
		return fmt.Errorf("clipboard text of %d bytes is too long for the Mac", len(text))
	}
	msg, err := applePasteboardMessage(text)
	if err != nil {
		return fmt.Errorf("packing the clipboard for the Mac: %w", err)
	}
	if err := p.write(msg); err != nil {
		return fmt.Errorf("sending the clipboard to the Mac: %w", err)
	}
	return nil
}

// lockedWriter lets the client relay and the pasteboard take turns writing
// whole messages to the server.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
