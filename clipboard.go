package main

// An image on the clipboard, saved as a file the prompt can name. Terminals
// pass on only text, so this asks the system's own tools for it.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var errNoImage = errors.New("there is no image on the clipboard")

const windowsClipboard = `Add-Type -AssemblyName System.Windows.Forms,System.Drawing
$i = [Windows.Forms.Clipboard]::GetImage()
if ($i) { $m = New-Object IO.MemoryStream; $i.Save($m, [Drawing.Imaging.ImageFormat]::Png); [Convert]::ToBase64String($m.ToArray()) }`

// clipboardTools are the commands that can print the image, and how to read
// what each prints.
func clipboardTools() (commands [][]string, decode func([]byte) ([]byte, error)) {
	raw := func(b []byte) ([]byte, error) { return b, nil }
	powershell := [][]string{{"powershell.exe", "-NoProfile", "-STA", "-Command", windowsClipboard}}
	fromBase64 := func(b []byte) ([]byte, error) { return base64.StdEncoding.DecodeString(strings.TrimSpace(string(b))) }
	switch {
	case runtime.GOOS == "windows" || isWSL():
		return powershell, fromBase64
	case runtime.GOOS == "darwin": // prints «data PNGf89504E47...»
		return [][]string{{"/usr/bin/osascript", "-e", "the clipboard as «class PNGf»"}}, func(b []byte) ([]byte, error) {
			s := strings.TrimSuffix(strings.TrimSpace(string(b)), "»")
			_, data, ok := strings.Cut(s, "PNGf")
			if !ok {
				return nil, errNoImage
			}
			return hex.DecodeString(data)
		}
	}
	return [][]string{{"wl-paste", "--no-newline", "--type", "image/png"},
		{"xclip", "-selection", "clipboard", "-t", "image/png", "-o"}}, raw
}

// pasteImage saves the clipboard's image in dir and returns its path.
func pasteImage(dir string) (string, error) {
	commands, decode := clipboardTools()
	found := false
	cwd, _ := os.Getwd()
	for _, c := range commands {
		program, err := exec.LookPath(c[0])
		// Not one a project brought along: this runs outside the sandbox.
		if err != nil || !filepath.IsAbs(program) || within(realPath(program), realPath(cwd)) {
			continue
		}
		found = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var out bytes.Buffer
		cmd := exec.CommandContext(ctx, program, c[1:]...)
		cmd.Stdout = &out
		err = cmd.Run()
		cancel()
		if err != nil {
			continue
		}
		data, err := decode(out.Bytes())
		if err != nil || !strings.HasPrefix(sniff(data), "image/") {
			continue
		}
		if len(data) > maxImage {
			return "", errors.New("the image on the clipboard is too large to send")
		}
		path := filepath.Join(dir, time.Now().Format("20060102-150405")+"-"+randHex(2)+".png")
		return path, writeFile(path, data)
	}
	if !found {
		return "", errors.New("pasting an image needs " + commands[0][0] + " (or xclip on X11)")
	}
	return "", errNoImage
}
