package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/draw"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

//go:embed screen_text.ps1
var screenScript string

func recognizeScreen(ctx context.Context, img image.Image) (screenText, error) {
	unavailable := errors.New("Windows 文字识别不可用。可以直接粘贴微信聊天文字。")
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return screenText{}, unavailable
	}
	// Only the selected pixels travel over stdin. Never put chat text, file
	// names or image data in the script, command line or a temporary file.
	bounds := img.Bounds()
	pixels := image.NewRGBA(bounds)
	draw.Draw(pixels, bounds, img, bounds.Min, draw.Src)
	for i := 0; i < len(pixels.Pix); i += 4 {
		pixels.Pix[i], pixels.Pix[i+2] = pixels.Pix[i+2], pixels.Pix[i]
	}
	var input bytes.Buffer
	input.Grow(8 + len(pixels.Pix))
	_ = binary.Write(&input, binary.LittleEndian, [2]int32{int32(bounds.Dx()), int32(bounds.Dy())})
	input.Write(pixels.Pix)
	cmd := exec.CommandContext(ctx, filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NonInteractive", "-Command", screenScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Stdin = &input
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return screenText{}, errors.New("识别超时或已取消，请缩小选区再试")
	}
	if err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 4 {
			return screenText{}, errors.New("未检测到 Windows 中文文字识别组件。请在系统语言选项中安装中文的光学字符识别，或直接粘贴文字。")
		}
		return screenText{}, unavailable
	}
	var result screenText
	if err := json.Unmarshal(out, &result); err != nil {
		return screenText{}, unavailable
	}
	return result, nil
}
