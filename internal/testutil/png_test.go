package testutil

import "testing"

// 守住测试图本身：任何一块 CRC 错了都会让上游返回 400，
// 而失败原因会被误判成被测代码的问题。
func TestGeneratedPNGIsValid(t *testing.T) {
	for _, size := range []int{1, 2, 8} {
		if bad := CheckPNG(RedPNG(size)); bad != "" {
			t.Errorf("size=%d 的 PNG 有问题: %s", size, bad)
		}
	}
}

func TestCheckPNGDetectsCorruption(t *testing.T) {
	data := RedPNG(1)
	// 翻转 IDAT 里的一个字节，CRC 校验应当失败。
	corrupted := append([]byte{}, data...)
	for i := range corrupted {
		if string(corrupted[i:i+4]) == "IDAT" && i+8 < len(corrupted) {
			corrupted[i+8] ^= 0xff
			break
		}
	}
	if bad := CheckPNG(corrupted); bad == "" {
		t.Fatal("损坏的 PNG 应被检出")
	}
}

func TestValidPNGDataURLPrefix(t *testing.T) {
	if got := ValidPNGDataURL(1); got[:len("data:image/png;base64,")] != "data:image/png;base64," {
		t.Fatalf("data URL 前缀不正确: %s", got[:40])
	}
}
