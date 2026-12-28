// Package proto 实现隧道内层的帧编解码，服务端与客户端共用。
//
// 帧格式：1 字节类型 + 24 位大端长度 + 载荷。
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Type 是帧类型。
type Type uint8

const (
	TypeHello    Type = 0x01
	TypeHelloAck Type = 0x02
	TypeIP       Type = 0x03
	TypePing     Type = 0x04
	TypePong     Type = 0x05
	TypeBye      Type = 0x06

	// TypeUDPPort 是客户端在控制通道上告诉服务端「我的 UDP 数据口在这个端口」。
	// UDP 模式下数据不再走这条 TCP 连接，服务端得知道往哪发。
	TypeUDPPort Type = 0x07
)

func (t Type) String() string {
	switch t {
	case TypeHello:
		return "HELLO"
	case TypeHelloAck:
		return "HELLO_ACK"
	case TypeIP:
		return "IP"
	case TypePing:
		return "PING"
	case TypePong:
		return "PONG"
	case TypeBye:
		return "BYE"
	case TypeUDPPort:
		return "UDP_PORT"
	case TypeMemberAck:
		return "MEMBER_ACK"
	default:
		return fmt.Sprintf("TYPE(0x%02X)", uint8(t))
	}
}

const (
	// HeaderSize 是帧头长度。
	HeaderSize = 4

	// MaxPayload 留出余量覆盖 1500 字节 MTU 再加帧头，同时挡住对端声称的大长度，
	// 避免被一个畸形帧骗去分配 16 MiB。
	MaxPayload = 2048
)

var (
	ErrPayloadTooLarge = errors.New("proto: payload too large")
)

// WriteFrame 写一帧。超长时在写出任何字节之前就返回错误，避免在对端留下半个帧。
//
// 帧头与载荷拼成一个连续切片单次写出（而不是先写 4 字节头再写载荷）：
//   - 减少一次 TLS 记录封装与底层 Write 系统调用；
//   - 一帧对外是一次完整提交（交给 crypto/tls 也只封装成一条 TLS 记录），
//     消除「帧头已进流、载荷写超时/失败」留下残缺帧头的窗口。
//
// 调用方在 Write 返回任何非 nil 错误时必须关闭该连接（TLS 写错后 out.err 会置位，
// 连接已不可复用）。字节级线上格式与旧版完全一致。
func WriteFrame(w io.Writer, t Type, payload []byte) error {
	if len(payload) > MaxPayload {
		return fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, len(payload), MaxPayload)
	}
	buf := make([]byte, HeaderSize+len(payload))
	buf[0] = byte(t)
	buf[1] = byte(len(payload) >> 16)
	buf[2] = byte(len(payload) >> 8)
	buf[3] = byte(len(payload))
	copy(buf[HeaderSize:], payload)
	for off := 0; off < len(buf); {
		n, err := w.Write(buf[off:])
		off += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// ReadFrame 读一帧。未知类型如实返回，由上层决定忽略 —— 将来加帧类型不会打断已发布的客户端。
func ReadFrame(r io.Reader) (Type, []byte, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int(hdr[1])<<16 | int(hdr[2])<<8 | int(hdr[3])
	if n > MaxPayload {
		return 0, nil, fmt.Errorf("%w: %d > %d", ErrPayloadTooLarge, n, MaxPayload)
	}
	if n == 0 {
		return Type(hdr[0]), nil, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return Type(hdr[0]), buf, nil
}

// PutUint32/GetUint32 供握手载荷复用，避免各处重复 import encoding/binary。
func PutUint32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

func GetUint32(b []byte) (uint32, bool) {
	if len(b) != 4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(b), true
}
