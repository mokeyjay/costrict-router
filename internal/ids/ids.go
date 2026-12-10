package ids

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"time"
)

// UUID 生成 v4 UUID，用于不要求时间有序的本地标识（如 zgsm-task-id）。
func UUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("生成 UUID 失败: %w", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return formatUUID(b)
}

// UUIDv7 生成 v7 UUID（高 48 位为毫秒时间戳），对齐 csc 的 createUuidV7。
// csc 用它作为 X-Request-ID：时间有序便于上游按时间范围检索请求记录。
func UUIDv7() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("生成 UUID 失败: %w", err))
	}
	binary.BigEndian.PutUint64(b[0:8], uint64(time.Now().UnixMilli())<<16)
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80
	return formatUUID(b)
}

func formatUUID(b [16]byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
