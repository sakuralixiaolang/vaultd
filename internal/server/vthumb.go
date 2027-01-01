package server

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"image/jpeg"
	"io"
	"strings"

	"vaultd/internal/vault"
)

// 云端缩略图（vthumb）是「手机上顺手做好的 512px 小图」，跟着照片一起传进密文库。
//
// 为什么要有这一层：139 云盘的 /file/list 虽然带 thumbnailUrls，但密文库里的
// 文件名是密文、扩展名也不保留，云端根本不知道那是个 JPG，所以永远给不出缩略图。
// 结果就是「看一屏照片 = 下几百兆原图」。手机同步时原图本来就在本地，顺手压一张
// 40KB 的 512px 小图传上去，任何设备（包括重装 App、换手机、PC 端）打开相册
// 都只需要下几 KB。
//
// 它们集中放在根目录的 .vthumbs 下，用「路径的 SHA1」当文件名，并按前两位十六进制
// 分成 256 个子目录：139 的列目录是 100 条一页的顺序请求，几千张照片如果平铺在
// 同一个目录里，每次查一张小图都要翻几十页，所以散开存。
// 不污染相册目录、不在界面上出现，改动照片名也只是退回下原图，不会出错。
const (
	vthumbDir      = ".vthumbs"
	maxVThumbBytes = 4 << 20
)

var errNoVThumb = errors.New("没有云端缩略图")

func vthumbKey(remote string) string {
	sum := sha1.Sum([]byte(strings.Trim(remote, "/")))
	return hex.EncodeToString(sum[:])
}

func vthumbPath(remote string) string {
	k := vthumbKey(remote)
	return vthumbDir + "/" + k[:2] + "/" + k + ".jpg"
}

// readVThumb 取云端小图。不存在时返回 errNoVThumb，调用方退回下原图。
func (s *Server) readVThumb(ctx context.Context, v *vault.Vault, remote string) ([]byte, error) {
	rc, err := v.OpenFull(ctx, vthumbPath(remote))
	if err != nil {
		return nil, errNoVThumb
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, maxVThumbBytes))
	if err != nil || len(raw) < 128 {
		return nil, errNoVThumb
	}
	if _, err := jpeg.DecodeConfig(bytes.NewReader(raw)); err != nil {
		return nil, errNoVThumb
	}
	return raw, nil
}