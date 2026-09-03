package notify

import (
	"fmt"
	"log/slog"
	"os/exec"
	"runtime"
)

// SendNotification 发送系统桌面通知（支持 macOS）
func SendNotification(title, message string) {
	if runtime.GOOS == "darwin" {
		script := fmt.Sprintf(`display notification %q with title %q sound name "default"`, message, title)
		cmd := exec.Command("osascript", "-e", script)
		if err := cmd.Run(); err != nil {
			slog.Warn("发送 macOS 桌面通知失败", "error", err)
		} else {
			slog.Info("已发送 macOS 桌面通知", "title", title, "message", message)
		}
	}
}
