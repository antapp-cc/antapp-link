package proto

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type recordWriter struct {
	calls  int
	buf    bytes.Buffer
	maxLen int
}

func (rw *recordWriter) Write(p []byte) (int, error) {
	rw.calls++
	if len(p) > rw.maxLen {
		rw.maxLen = len(p)
	}
	return rw.buf.Write(p)
}

// WriteFrame 必须把帧头与载荷合并进同一次 Write 提交：避免分两次 Write 时第一次成功、
// 第二次超时在字节流里留下裸帧头。线上字节内容必须与旧版完全一致。
func TestWriteFrameWritesHeaderAndPayloadInSingleCall(t *testing.T) {
	rw := &recordWriter{}
	if err := WriteFrame(rw, TypePing, []byte("12345678")); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	if rw.calls != 1 {
		t.Fatalf("一次控制帧应只调用一次 Write，实际 %d 次", rw.calls)
	}
	want := append([]byte{byte(TypePing), 0, 0, 8}, []byte("12345678")...)
	if !bytes.Equal(rw.buf.Bytes(), want) {
		t.Fatalf("线上字节不匹配: got % x want % x", rw.buf.Bytes(), want)
	}
}

type shortWriter struct{ limit int }

func (s shortWriter) Write(p []byte) (int, error) {
	if len(p) > s.limit {
		return s.limit, io.ErrShortWrite
	}
	return len(p), nil
}

type zeroWriter struct{}

func (zeroWriter) Write([]byte) (int, error) { return 0, nil }

func TestWriteFrameShortAndZeroWritesReturnError(t *testing.T) {
	if err := WriteFrame(shortWriter{limit: 3}, TypeIP, []byte("01234567")); err == nil {
		t.Fatal("短写且带错误必须向上返回错误，不能静默丢尾部字节")
	}
	if err := WriteFrame(zeroWriter{}, TypePing, nil); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Write 返回 0 字节且无错误应报 io.ErrShortWrite，实际 %v", err)
	}
}
