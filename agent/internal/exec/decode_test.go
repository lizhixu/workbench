package exec

import (
	"bytes"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func gbkBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(s))
	if err != nil {
		t.Fatalf("encode %q: %v", s, err)
	}
	return b
}

func TestOutDecoderASCIIPassthrough(t *testing.T) {
	d := newOutDecoder()
	in := []byte("hello world\n")
	if out := d.decode(in); !bytes.Equal(out, in) {
		t.Fatalf("ascii changed: %q", out)
	}
	if d.mode != encodingUndecided {
		t.Fatalf("ascii should not decide the mode, got %d", d.mode)
	}
}

func TestOutDecoderUTF8Passthrough(t *testing.T) {
	d := newOutDecoder()
	in := []byte("命令执行失败：找不到路径\n")
	if out := d.decode(in); !bytes.Equal(out, in) {
		t.Fatalf("utf8 changed: %q", out)
	}
	if d.mode != encodingUTF8 {
		t.Fatalf("expected utf8 mode, got %d", d.mode)
	}
}

func TestOutDecoderGBKToUTF8(t *testing.T) {
	d := newOutDecoder()
	want := "无法将“Get-Date”项识别为 cmdlet\n"
	got := d.decode(gbkBytes(t, want))
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if d.mode != encodingGBK {
		t.Fatalf("expected gbk mode, got %d", d.mode)
	}
}

// A GBK pair split across two writes must still decode to one rune.
func TestOutDecoderGBKSplitPair(t *testing.T) {
	d := newOutDecoder()
	raw := gbkBytes(t, "中文测试")
	var got []byte
	for i := 0; i < len(raw); i += 3 {
		end := i + 3
		if end > len(raw) {
			end = len(raw)
		}
		got = append(got, d.decode(raw[i:end])...)
	}
	got = append(got, d.decodeTail()...)
	if string(got) != "中文测试" {
		t.Fatalf("got %q", got)
	}
}

// A UTF-8 character split across writes must not be mistaken for GBK.
func TestOutDecoderUTF8SplitRune(t *testing.T) {
	d := newOutDecoder()
	in := []byte("中文输出\n")
	if out := d.decode(in[:1]); len(out) != 0 {
		t.Fatalf("expected the partial rune to be held, got %q", out)
	}
	rest := d.decode(in[1:])
	if string(rest) != string(in) {
		t.Fatalf("got %q, want %q", rest, in)
	}
	if d.mode != encodingUTF8 {
		t.Fatalf("expected utf8 mode, got %d", d.mode)
	}
}

func TestOutDecoderHeldTailFlushed(t *testing.T) {
	d := newOutDecoder()
	in := []byte("中文")
	_ = d.decode([]byte{in[0]})
	out := append(d.decode(in[1:]), d.decodeTail()...)
	if string(out) != "中文" {
		t.Fatalf("got %q", out)
	}
}
