// Output decoding for Windows hosts.
//
// Windows shells hand the agent raw bytes in the console code page encoding:
// PowerShell 5.1 (the default `powershell` the agent spawns) writes both its
// own messages and native-command output as GBK/CP936 on a zh-CN box. The panel
// renders everything as UTF-8, so Chinese output showed up as "����λ��"
// mojibake. There is no reliable flag to hand the shell, and forcing
// `[Console]::OutputEncoding = UTF8` would instead garble native tools that
// still emit CP936 — so the agent sniffs the stream once and decodes GBK to
// UTF-8 only when the bytes are not valid UTF-8.
//
// The sniff is per stream and stateful: a shell may split a multi-byte
// character across writes, so a chunk that ends mid-sequence must neither flip
// a UTF-8 stream to GBK nor drop the incomplete tail of a GBK pair.
package exec

import (
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

const (
	encodingUndecided = iota
	encodingUTF8
	encodingGBK
)

// outDecoder converts one output stream to UTF-8. It is not safe for
// concurrent use; chunkWriter guards it with its mutex.
type outDecoder struct {
	mode    int
	gbk     transform.Transformer
	pending []byte // undecided bytes held back until the stream can be classified
	tail    []byte // GBK bytes of a pair split across writes, kept between calls
}

func newOutDecoder() *outDecoder { return &outDecoder{} }

// decode returns the UTF-8 form of p. Pure-ASCII bytes pass straight through
// while the encoding is still undecided, so a stream only pays the buffering
// cost once it emits its first non-ASCII byte.
func (d *outDecoder) decode(p []byte) []byte {
	if len(p) == 0 {
		return p
	}
	if d.mode == encodingUndecided {
		if len(d.pending) == 0 && isASCII(p) {
			return p
		}
		d.pending = append(d.pending, p...)
		if isASCII(d.pending) {
			out := d.pending
			d.pending = nil
			return out
		}
		switch classify(d.pending) {
		case encodingUndecided:
			// Hold until the next write completes the multi-byte character.
			return nil
		case encodingUTF8:
			d.mode = encodingUTF8
			out := d.pending
			d.pending = nil
			return out
		default:
			d.mode = encodingGBK
			d.gbk = simplifiedchinese.GBK.NewDecoder()
			buf := d.pending
			d.pending = nil
			return d.decodeGBK(buf)
		}
	}
	if d.mode == encodingUTF8 {
		return p
	}
	return d.decodeGBK(p)
}

// decodeTail flushes anything the decoder held back at end of stream.
func (d *outDecoder) decodeTail() []byte {
	if d.mode == encodingUndecided && len(d.pending) > 0 {
		buf := d.pending
		d.pending = nil
		if utf8.Valid(buf) {
			return buf
		}
		d.gbk = simplifiedchinese.GBK.NewDecoder()
		return d.decodeGBK(buf)
	}
	if d.mode != encodingGBK || d.gbk == nil {
		return nil
	}
	if len(d.tail) == 0 {
		return nil
	}
	// End of stream: let the transformer finish with the bytes it was waiting
	// on. A lone lead byte has no valid output; drop it rather than leak a
	// half-decoded sequence.
	dst := make([]byte, len(d.tail)*3+16)
	n, _, err := d.gbk.Transform(dst, d.tail, true)
	d.tail = nil
	if err != nil {
		return nil
	}
	return dst[:n]
}

// decodeGBK converts GBK bytes to UTF-8. A pair split across writes is kept in
// d.tail and prepended on the next call, since the GBK transformer itself is
// stateless.
func (d *outDecoder) decodeGBK(p []byte) []byte {
	src := p
	if len(d.tail) > 0 {
		src = append(append([]byte(nil), d.tail...), p...)
		d.tail = nil
	}
	var out []byte
	for len(src) > 0 {
		dst := make([]byte, len(src)*3+16)
		nDst, nSrc, err := d.gbk.Transform(dst, src, false)
		out = append(out, dst[:nDst]...)
		src = src[nSrc:]
		switch err {
		case nil:
			return out
		case transform.ErrShortSrc:
			// A multi-byte character was cut off by the write boundary; copy
			// the remainder (src may alias the caller's buffer).
			d.tail = append(d.tail[:0], src...)
			return out
		case transform.ErrShortDst:
			continue
		default:
			// A malformed byte cannot be converted; keep the raw remainder so
			// one bad line does not blank the rest of the stream.
			out = append(out, src...)
			return out
		}
	}
	return out
}

func isASCII(p []byte) bool {
	for _, b := range p {
		if b >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// classify decides the stream encoding for the buffered, not-yet-decided bytes.
// encodingUndecided means "wait for more bytes": the buffer ends in a partial
// UTF-8 sequence that could still turn out to be valid.
//
// Known limit: this is a one-shot sniff. A GBK stream whose first non-ASCII
// fragment happens to be valid UTF-8 on its own (e.g. GBK "一" = D2 BB, which
// UTF-8 reads as U+04BB) is locked to UTF-8 and the rest of the stream then
// shows up as mojibake. Rare in practice because real output usually brings
// more GBK bytes in the same write, and detecting it would need a code-page
// probe that Windows does not expose per stream.
func classify(p []byte) int {
	if utf8.Valid(p) {
		return encodingUTF8
	}
	if cut, ok := incompleteUTF8Tail(p); ok {
		// The prefix is real UTF-8 and at least one complete multi-byte rune
		// precedes the cut — a character split across writes, not GBK.
		if cut > 0 && hasMultiByteRune(p[:cut]) {
			return encodingUTF8
		}
		// Nothing decodable yet: hold a very short buffer, since a UTF-8
		// character split right at the start would look like this.
		if len(p) <= 3 {
			return encodingUndecided
		}
	}
	return encodingGBK
}

// incompleteUTF8Tail reports whether p is valid UTF-8 apart from a trailing
// rune cut off by the chunk boundary, and returns the length of that prefix.
func incompleteUTF8Tail(p []byte) (int, bool) {
	for cut := len(p) - 1; cut >= 0 && cut >= len(p)-3; cut-- {
		if !utf8.RuneStart(p[cut]) {
			continue
		}
		if !utf8.Valid(p[:cut]) {
			return 0, false
		}
		if !utf8.FullRune(p[cut:]) {
			return cut, true
		}
	}
	return 0, false
}

// hasMultiByteRune reports whether the valid UTF-8 prefix contains a rune
// outside ASCII — GBK lead bytes never produce one complete multi-byte rune
// followed by a valid prefix on their own.
func hasMultiByteRune(p []byte) bool {
	for len(p) > 0 {
		r, size := utf8.DecodeRune(p)
		if r == utf8.RuneError && size <= 1 {
			return false
		}
		if r >= utf8.RuneSelf {
			return true
		}
		p = p[size:]
	}
	return false
}
