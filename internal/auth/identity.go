package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/user"
	"regexp"
	"runtime"
	"strings"
)

var machineCodePattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// GenerateMachineCode 按 csc 的算法生成 machine_code：
// sha256("{platform}-{hostname}-{username}")，同一台机器上始终得到同一个值。
//
// 与 csc src/costrict/provider/credentials.ts 的 generateMachineId 对齐：
// platform 取 Node os.platform() 的取值（Windows 为 win32），username 不含域前缀。
// 上游用它在 zgsm-client-id 里标识设备，随机值会让 router 每次部署都像一台新机器。
func GenerateMachineCode() string {
	sum := sha256.Sum256([]byte(machineIdentity()))
	return hex.EncodeToString(sum[:])
}

// machineIdentity 拼出参与 machine_code 摘要的机器标识。
// 取不到主机名或用户名时退化为空串，保证仍能产出稳定的 64 位十六进制值。
func machineIdentity() string {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = ""
	}
	return nodePlatform() + "-" + hostname + "-" + currentUsername()
}

// nodePlatform 把 runtime.GOOS 映射成 Node os.platform() 的取值。
// 两者的差异只在 Windows：Go 是 windows，Node 是 win32。
func nodePlatform() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

// currentUsername 返回不含域前缀的当前用户名，对齐 Node os.userInfo().username
// （Windows 下 Go 的 user.Current().Username 可能形如 "DOMAIN\\user"）。
func currentUsername() string {
	u, err := user.Current()
	if err != nil || u.Username == "" {
		return ""
	}
	if i := strings.LastIndexAny(u.Username, `\/`); i >= 0 {
		return u.Username[i+1:]
	}
	return u.Username
}

func ValidMachineCode(value string) bool {
	return machineCodePattern.MatchString(value)
}

// GenerateState 按 csc 的格式生成 OAuth state：两段 6 字节随机十六进制，用 . 连接。
func GenerateState() string {
	return randomHex(6) + "." + randomHex(6)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// 随机源不可用时退化为固定长度零值，避免登录流程直接中断；
		// state 只用于关联登录会话，不承载安全性。
		for i := range b {
			b[i] = 0
		}
	}
	return hex.EncodeToString(b)
}
