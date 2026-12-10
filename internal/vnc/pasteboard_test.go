package vnc

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"testing"
	"time"
)

// macFlavour is one flavour of a pasteboard archive as the Mac writes it.
type macFlavour struct {
	name string
	tags []string // keys and values in turn
	data string
}

// macArchive builds a Pasteboard message the way macOS 13 sends it: one item
// of flavours, compressed on a stream that ends with a sync flush.
func macArchive(t *testing.T, promises bool, flavours ...macFlavour) []byte {
	t.Helper()
	archive := binary.BigEndian.AppendUint32(nil, uint32(len(flavours)))
	for _, f := range flavours {
		archive = appendCounted(archive, []byte(f.name))
		archive = binary.BigEndian.AppendUint32(archive, 0)
		archive = binary.BigEndian.AppendUint32(archive, uint32(len(f.tags)/2))
		for _, tag := range f.tags {
			archive = appendCounted(archive, []byte(tag))
		}
		data := f.data
		if promises {
			data = ""
		}
		archive = appendCounted(archive, []byte(data))
	}
	var compressed bytes.Buffer
	z, _ := zlib.NewWriterLevel(&compressed, zlib.BestCompression)
	if _, err := z.Write(archive); err != nil {
		t.Fatal(err)
	}
	if err := z.Flush(); err != nil {
		t.Fatal(err)
	}
	msg := []byte{msgApplePasteboard, 0, 0, 0, 0, 0, 0, 7}
	if promises {
		msg[2] = applePromisesFlag
	}
	msg = binary.BigEndian.AppendUint32(msg, uint32(len(archive)))
	msg = binary.BigEndian.AppendUint32(msg, uint32(compressed.Len()))
	return append(msg, compressed.Bytes()...)
}

// textCopy is what the Mac's pasteboard holds after text is copied in an app.
func textCopy(text string) []macFlavour {
	return []macFlavour{
		{name: "public.utf8-plain-text", tags: []string{"com.apple.ostype", "utf8", "com.apple.nspboard-type", "NSStringPboardType", "public.mime-type", "text/plain;charset=utf-8"}, data: text},
		{name: "com.apple.traditional-mac-plain-text", tags: []string{"com.apple.ostype", "TEXT"}, data: "latin"},
	}
}

var pictureCopy = []macFlavour{{name: "public.png", tags: []string{"com.apple.ostype", "PNGf"}, data: "\x89PNG...."}}

func readPasteboardMessage(t *testing.T, msg []byte) pasteboardText {
	t.Helper()
	if msg[0] != msgApplePasteboard {
		t.Fatalf("message type %#x", msg[0])
	}
	r := bytes.NewReader(msg[1:])
	text, err := readApplePasteboard(r)
	if err != nil {
		t.Fatal(err)
	}
	if r.Len() != 0 {
		t.Fatalf("%d bytes of the message left unread", r.Len())
	}
	return text
}

func TestPasteboardFindsTheMacsText(t *testing.T) {
	text := "zażółć gęślą jaźń 📋"
	if got := readPasteboardMessage(t, macArchive(t, false, textCopy(text)...)); !got.Found || got.Text != text || got.Promised {
		t.Errorf("full archive: %+v", got)
	}
	if got := readPasteboardMessage(t, macArchive(t, true, textCopy(text)...)); !got.Promised || got.Found {
		t.Errorf("promises: %+v", got)
	}
	// Text after other flavours is found too.
	flavours := append(slices.Clone(pictureCopy), textCopy(text)...)
	if got := readPasteboardMessage(t, macArchive(t, false, flavours...)); got.Text != text {
		t.Errorf("text after a picture: %+v", got)
	}
	for name, msg := range map[string][]byte{
		"picture":   macArchive(t, false, pictureCopy...),
		"promises":  macArchive(t, true, pictureCopy...),
		"empty":     macArchive(t, false),
		"not UTF-8": macArchive(t, false, macFlavour{name: appleTextFlavour, data: "\xff\xfe"}),
	} {
		if got := readPasteboardMessage(t, msg); got != (pasteboardText{}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestPasteboardSkipsWhatItCannotRead(t *testing.T) {
	garbage := []byte{msgApplePasteboard, 0, 0, 0, 0, 0, 0, 0}
	garbage = binary.BigEndian.AppendUint32(garbage, 100)
	garbage = binary.BigEndian.AppendUint32(garbage, 5)
	garbage = append(garbage, 1, 2, 3, 4, 5)
	huge := []byte{msgApplePasteboard, 0, 0, 0, 0, 0, 0, 0}
	huge = binary.BigEndian.AppendUint32(huge, maxPasteboardArchive+1)
	huge = binary.BigEndian.AppendUint32(huge, 3)
	huge = append(huge, 1, 2, 3)
	// A flavour count no archive has.
	var counts bytes.Buffer
	z := zlib.NewWriter(&counts)
	_, _ = z.Write(binary.BigEndian.AppendUint32(nil, 1<<30))
	_ = z.Flush()
	bogus := []byte{msgApplePasteboard, 0, 0, 0, 0, 0, 0, 0}
	bogus = binary.BigEndian.AppendUint32(bogus, 4)
	bogus = binary.BigEndian.AppendUint32(bogus, uint32(counts.Len()))
	bogus = append(bogus, counts.Bytes()...)
	for name, msg := range map[string][]byte{"garbage": garbage, "huge": huge, "bogus counts": bogus} {
		if got := readPasteboardMessage(t, msg); got != (pasteboardText{}) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestPasteboardMessageIsWhatTheMacTakes(t *testing.T) {
	text := "to the Mac ĘŚĆ"
	msg, err := applePasteboardMessage(text)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(msg[:8], []byte{msgApplePasteboard, 0, 0, 0, 0, 0, 0, 0}) {
		t.Errorf("header %v", msg[:8])
	}
	if got := readPasteboardMessage(t, msg); got.Text != text {
		t.Errorf("read back %+v", got)
	}
	// The Mac ignores an archive whose stream is closed, so it must end with
	// a sync flush.
	if !bytes.HasSuffix(msg, []byte{0, 0, 0xff, 0xff}) {
		t.Errorf("stream does not end with a sync flush: % x", msg[len(msg)-6:])
	}
}

func TestAppleViewerInfoListsOnlyMiscStatus(t *testing.T) {
	info := appleViewerInfo()
	if len(info) != 66 || info[0] != msgAppleViewerInfo || binary.BigEndian.Uint16(info[2:]) != 62 {
		t.Fatalf("ViewerInfo % x", info)
	}
	for i, b := range info[4:] {
		if want := byte(0); i+4 == 36 {
			want = 0x08
			if b != want {
				t.Errorf("byte %d = %#x, want %#x", i+4, b, want)
			}
		} else if b != want {
			t.Errorf("byte %d = %#x, want 0", i+4, b)
		}
	}
}

// appleMac is the server side of a macOS Screen Sharing session that shares
// its pasteboard: it checks the bridge's opening messages, answers fetches,
// and records what the bridge puts on its pasteboard.
type appleMac struct {
	t *testing.T
	// stream is sent after the client's first messages, with a MiscStatus
	// saying the pasteboard changed in front of it.
	stream   []byte
	text     string
	encs     chan []int32
	fetches  chan bool // true for a fetch of promises
	received chan string
	conn     net.Conn
}

func newAppleMac(t *testing.T, stream []byte, text string) *appleMac {
	return &appleMac{t: t, stream: stream, text: text, encs: make(chan []int32, 1),
		fetches: make(chan bool, 4), received: make(chan string, 4)}
}

func (m *appleMac) target(send, receive bool, received chan<- string) Target {
	return Target{
		FullColor: true,
		Dial: func(context.Context) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				_, _ = fakeServer{version: "RFB 003.889\n", types: []byte{securityNone}, session: m.serve}.serve(server)
			}()
			return client, nil
		},
		Clipboard: &ClipboardSync{
			Allowed:  func() (bool, bool) { return send, receive },
			Received: func(_, text string) { received <- text },
		},
	}
}

func (m *appleMac) serve(conn net.Conn) error {
	m.conn = conn
	init := binary.BigEndian.AppendUint16(nil, 64)
	init = binary.BigEndian.AppendUint16(init, 48)
	init = append(init, noVNCFormat.bytes()...)
	init = binary.BigEndian.AppendUint32(init, 3)
	init = append(init, "mac"...)
	if _, err := conn.Write(init); err != nil {
		return err
	}
	in := bufio.NewReader(conn)
	read := func(n int) ([]byte, error) {
		b := make([]byte, n)
		_, err := io.ReadFull(in, b)
		return b, err
	}
	expect := func(want []byte) error {
		got, err := read(len(want))
		if err == nil && !bytes.Equal(got, want) {
			m.t.Errorf("client sent % x, want % x", got, want)
		}
		return err
	}
	// The opening messages come before the client's own first message.
	if err := expect(appleViewerInfo()); err != nil {
		return err
	}
	if err := expect(appleAutoPasteboardStart()); err != nil {
		return err
	}
	status := []byte{msgAppleMiscStatus, 0, 0, 4, 0, 1, 0, appleStatusPasteboardChanged}
	heartbeat := []byte{msgAppleMiscStatus, 0, 0, 4, 0, 1, 0, 4}
	for {
		kind, err := in.ReadByte()
		if err != nil {
			return err
		}
		switch kind {
		case msgSetPixelFormat:
			_, err = read(19)
		case msgSetEncodings:
			var header, list []byte
			if header, err = read(3); err == nil {
				list, err = read(4 * int(binary.BigEndian.Uint16(header[1:])))
			}
			var encs []int32
			for i := 0; i+4 <= len(list); i += 4 {
				encs = append(encs, int32(binary.BigEndian.Uint32(list[i:])))
			}
			m.encs <- encs
		case msgUpdateRequest:
			if _, err = read(9); err == nil && m.stream != nil {
				_, err = conn.Write(slices.Concat(heartbeat, status, m.stream))
				m.stream = nil
			}
		case msgAppleFetchPasteboard:
			var body []byte
			if body, err = read(7); err == nil {
				promises := body[0]&applePromisesFlag != 0
				m.fetches <- promises
				reply := macArchive(m.t, promises, textCopy(m.text)...)
				if !promises {
					// A bell after the pasteboard shows the client got
					// nothing in between.
					reply = append(reply, msgBell)
				}
				_, err = conn.Write(reply)
			}
		case msgApplePasteboard:
			var text pasteboardText
			if text, err = readApplePasteboard(in); err == nil {
				m.received <- text.Text
			}
		case msgKeyEvent:
			_, err = read(7)
		default:
			m.t.Errorf("unexpected client message %d", kind)
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// standardStream is a server stream in every message and encoding the bridge
// passes on unconverted, for the 32-bit format noVNC asks for.
func standardStream() []byte {
	rect := func(x, y, w, h int, enc int32) []byte {
		b := binary.BigEndian.AppendUint16(nil, uint16(x))
		b = binary.BigEndian.AppendUint16(b, uint16(y))
		b = binary.BigEndian.AppendUint16(b, uint16(w))
		b = binary.BigEndian.AppendUint16(b, uint16(h))
		return binary.BigEndian.AppendUint32(b, uint32(enc))
	}
	counted := func(data string) []byte { return appendCounted(nil, []byte(data)) }
	return slices.Concat(
		[]byte{msgFramebufferUpdate, 0, 0, 7},
		rect(0, 0, 2, 2, encodingRaw), bytes.Repeat([]byte{1, 2, 3, 0}, 4),
		rect(4, 4, 2, 2, encodingCopyRect), []byte{0, 1, 0, 2},
		rect(0, 0, 4, 4, encodingZlib), counted("zlib!"),
		rect(0, 0, 8, 8, encodingZRLE), counted("zrle data"),
		rect(1, 1, 3, 2, encodingCursor), bytes.Repeat([]byte{9}, 3*2*4), []byte{0xe0, 0xc0},
		rect(0, 0, 64, 48, encodingDesktopSize),
		rect(0, 0, 0, 0, encodingDesktopName), counted("mac2"),
		[]byte{msgBell},
		[]byte{msgServerCutText, 0, 0, 0}, counted("hi"),
		[]byte{msgSetColourMap, 0, 0, 0, 0, 1, 1, 2, 3, 4, 5, 6},
	)
}

func TestBridgeSharesTheMacsPasteboard(t *testing.T) {
	stream := standardStream()
	mac := newAppleMac(t, stream, "copied on the Mac ✓")
	received := make(chan string, 4)
	bridge := NewBridge(false)
	defer bridge.Close()
	session := open(t, bridge, mac.target(true, true, received))
	if !session.Apple || session.ReducedColor || !session.Clipboard {
		t.Fatalf("session %+v", session)
	}
	if err := bridge.SendClipboard(session.ID, "too early"); !errors.Is(err, ErrClipboardNotShared) {
		t.Errorf("before the client connects: %v", err)
	}
	conn, _, err := dial(t, session.ProxyAddress, webviewOrigin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	noVNCHandshake(t, conn)
	readExactly(t, conn, serverInitFixedLength+3)
	noVNCInit(t, conn, noVNCFormat)
	// Encodings the bridge cannot read through are not offered.
	if encs := <-mac.encs; !slices.Equal(encs, []int32{1, 16, 6, 0, -26, -254, -223, -224, -307, -1063131698, -239}) {
		t.Errorf("server offered %v", encs)
	}
	// The Mac's own messages are taken out; the rest reaches the client as
	// the server sent it, and the bell after the pasteboard comes next.
	if got := readExactly(t, conn, len(stream)+1); !bytes.Equal(got, append(slices.Clone(stream), msgBell)) {
		t.Errorf("client got\n% x\nwant\n% x", got, append(slices.Clone(stream), msgBell))
	}
	if fetches := []bool{<-mac.fetches, <-mac.fetches}; !slices.Equal(fetches, []bool{true, false}) {
		t.Errorf("fetches %v", fetches)
	}
	select {
	case text := <-received:
		if text != mac.text {
			t.Errorf("received %q", text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the Mac's text did not arrive")
	}

	// Text goes to the Mac between the client's own messages.
	send(t, conn, []byte{msgKeyEvent, 1, 0, 0, 0, 0, 0, 'a'})
	if err := bridge.SendClipboard(session.ID, "from here ĘŚ"); err != nil {
		t.Fatal(err)
	}
	send(t, conn, []byte{msgKeyEvent, 0, 0, 0, 0, 0, 0, 'a'})
	select {
	case text := <-mac.received:
		if text != "from here ĘŚ" {
			t.Errorf("Mac got %q", text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the text did not reach the Mac")
	}
}

func TestBridgeKeepsThePasteboardToTheAllowedDirections(t *testing.T) {
	mac := newAppleMac(t, []byte{msgBell}, "secret")
	received := make(chan string, 4)
	bridge := NewBridge(false)
	defer bridge.Close()
	session := open(t, bridge, mac.target(false, false, received))
	conn, _, err := dial(t, session.ProxyAddress, webviewOrigin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	noVNCHandshake(t, conn)
	readExactly(t, conn, serverInitFixedLength+3)
	noVNCInit(t, conn, noVNCFormat)
	<-mac.encs
	// The bell after the change shows the change was read and dropped.
	if got := readExactly(t, conn, 1); got[0] != msgBell {
		t.Fatalf("client got %v", got)
	}
	if err := bridge.SendClipboard(session.ID, "x"); !errors.Is(err, ErrClipboardNotShared) {
		t.Errorf("sending while not allowed: %v", err)
	}
	select {
	case promises := <-mac.fetches:
		t.Errorf("fetched the pasteboard (promises %v) while receiving is off", promises)
	case text := <-received:
		t.Errorf("received %q", text)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestBridgeLeavesOtherServersClipboardToTheClient(t *testing.T) {
	bridge := NewBridge(false)
	defer bridge.Close()
	target := noAuthTarget(nil)
	target.Clipboard = &ClipboardSync{}
	session := open(t, bridge, target)
	if session.Clipboard {
		t.Errorf("session %+v", session)
	}
	if err := bridge.SendClipboard(session.ID, "x"); !errors.Is(err, ErrClipboardNotShared) {
		t.Errorf("SendClipboard: %v", err)
	}
}
