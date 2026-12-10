// Package testutil 提供测试用的辅助数据生成。
//
// 单独成包而不是放进某个包的 _test.go，是为了让 compat、proxy 等多个包的测试
// 都能引用同一份实现。
package testutil

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
)

// ValidPNGDataURL 生成一张 size×size 的合法纯红 PNG 的 data URL。
//
// 不要在测试里手写 PNG 的 base64：之前用过一张 IDAT 块 CRC 校验失败的损坏图，
// 上游返回 400 后被误判成"视觉模型不支持图片"，白查了一轮。
func ValidPNGDataURL(size int) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(RedPNG(size))
}

// RedPNG 生成 size×size 的纯红 PNG 字节。
func RedPNG(size int) []byte {
	chunk := func(kind string, data []byte) []byte {
		out := make([]byte, 0, len(data)+12)
		out = binary.BigEndian.AppendUint32(out, uint32(len(data)))
		out = append(out, kind...)
		out = append(out, data...)
		return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(append([]byte(kind), data...)))
	}

	// 每行以 filter 字节 0 开头，后接 size 个 RGB 像素。
	raw := make([]byte, 0, size*(1+size*3))
	for y := 0; y < size; y++ {
		raw = append(raw, 0)
		for x := 0; x < size; x++ {
			raw = append(raw, 0xff, 0x00, 0x00)
		}
	}

	header := binary.BigEndian.AppendUint32(nil, uint32(size))
	header = binary.BigEndian.AppendUint32(header, uint32(size))
	header = append(header, 8, 2, 0, 0, 0) // 8 位深度、RGB 颜色类型

	var buf bytes.Buffer
	writer := zlib.NewWriter(&buf)
	_, _ = writer.Write(raw)
	_ = writer.Close()

	out := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	out = append(out, chunk("IHDR", header)...)
	out = append(out, chunk("IDAT", buf.Bytes())...)
	out = append(out, chunk("IEND", nil)...)
	return out
}

// CheckPNG 逐块校验 PNG 的 CRC，返回第一个出错的块名；全部正确时返回空串。
// 用来守住测试图本身——图坏了会让上游返回 400，失败原因容易被误判成被测代码的问题。
func CheckPNG(data []byte) string {
	if len(data) < 8 || string(data[:8]) != "\x89PNG\r\n\x1a\n" {
		return "signature"
	}
	for offset := 8; offset+12 <= len(data); {
		length := int(binary.BigEndian.Uint32(data[offset : offset+4]))
		kind := data[offset+4 : offset+8]
		if offset+12+length > len(data) {
			return string(kind) + "(truncated)"
		}
		body := data[offset+8 : offset+8+length]
		declared := binary.BigEndian.Uint32(data[offset+8+length : offset+12+length])
		actual := crc32.ChecksumIEEE(append(append([]byte{}, kind...), body...))
		if declared != actual {
			return string(kind)
		}
		offset += 12 + length
		if string(kind) == "IEND" {
			return ""
		}
	}
	return "missing IEND"
}
