//go:build !windows

package main

import (
	"context"
	"errors"
	"image"
)

func recognizeScreen(context.Context, image.Image) (screenText, error) {
	return screenText{}, errors.New("当前系统不支持 Windows 文字识别，请直接粘贴聊天文字")
}
