package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// notifier shows a desktop notification, best effort: a missing tool, no desktop session or
// any failure shows nothing and reports nothing.
type notifier interface {
	Notify(title, text string)
}

// desktop is the notifier of `teamx inbox --follow`; tests replace it with a fake.
var desktop notifier = osNotifier{goos: runtime.GOOS}

// notifyTextRunes bounds the notification text.
const notifyTextRunes = 120

// notifyKeep is how long the record that an item was shown is kept.
const notifyKeep = 7 * 24 * time.Hour

// notifyOnce shows the notification for one inbox item unless any follow command of this user
// already showed it: the first process that creates the item's marker file in the state
// directory shows it, so several sessions of one person notify once. Without a state directory
// it shows the item anyway.
func notifyOnce(stateDir, scope, key, title, text string) {
	if stateDir != "" {
		dir := filepath.Join(stateDir, "notified")
		if err := os.MkdirAll(dir, 0o700); err == nil {
			sum := sha256.Sum256([]byte(scope + "\x00" + key))
			f, err := os.OpenFile(filepath.Join(dir, hex.EncodeToString(sum[:12])), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return // shown already (or the marker cannot be written: better silent than twice)
			}
			f.Close()
			pruneNotified(dir)
		}
	}
	desktop.Notify(title, text)
}

func pruneNotified(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > notifyKeep {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// osNotifier calls the system's notification tool. The text never reaches a shell or a script
// source: it is passed as an argument or an environment variable.
type osNotifier struct{ goos string }

func (n osNotifier) Notify(title, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := notifyCommand(ctx, n.goos, title, text)
	if cmd == nil {
		return
	}
	if cmd.Run() == nil || n.goos != "windows" {
		return
	}
	// no toast (older Windows, no desktop): a message box through msg.exe
	if p, err := exec.LookPath("msg.exe"); err == nil {
		user := os.Getenv("USERNAME")
		if user == "" {
			user = "*"
		}
		_ = exec.CommandContext(ctx, p, user, "/TIME:60", title+": "+text).Run()
	}
}

// winToast shows $env:TEAMX_NOTIFY_TITLE / TEXT as a Windows toast under PowerShell's
// application id (an unregistered id shows nothing on Windows 10 and later).
const winToast = `$ErrorActionPreference='Stop'
[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] > $null
$t = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02)
$x = $t.GetElementsByTagName('text')
$x.Item(0).AppendChild($t.CreateTextNode($env:TEAMX_NOTIFY_TITLE)) > $null
$x.Item(1).AppendChild($t.CreateTextNode($env:TEAMX_NOTIFY_TEXT)) > $null
$app = '{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe'
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier($app).Show([Windows.UI.Notifications.ToastNotification]::new($t))`

// notifyCommand is the command that shows a notification on goos, nil when the tool is missing.
func notifyCommand(ctx context.Context, goos, title, text string) *exec.Cmd {
	look := func(name string) string {
		p, err := exec.LookPath(name)
		if err != nil {
			return ""
		}
		return p
	}
	switch goos {
	case "darwin":
		p := look("osascript")
		if p == "" {
			return nil
		}
		return exec.CommandContext(ctx, p, "-e", "on run argv", "-e",
			"display notification (item 2 of argv) with title (item 1 of argv)", "-e", "end run", title, text)
	case "windows":
		p := look("powershell.exe")
		if p == "" {
			return nil
		}
		cmd := exec.CommandContext(ctx, p, "-NoProfile", "-NonInteractive", "-Command", winToast)
		cmd.Env = append(os.Environ(), "TEAMX_NOTIFY_TITLE="+title, "TEAMX_NOTIFY_TEXT="+text)
		return cmd
	default:
		p := look("notify-send")
		if p == "" {
			return nil
		}
		return exec.CommandContext(ctx, p, "--app-name=teamx", "--", title, text)
	}
}
