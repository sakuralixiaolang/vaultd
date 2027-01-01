package server

import "testing"

// 主密钥不对时 rclone crypt 会把密文名解成随机字节：非法 UTF-8、U+FFFD、控制字符。
// 正常文件名（含中文、emoji、空格、标点）不能被误判。
func TestGarbledName(t *testing.T) {
	bad := []string{
		"<e@\ufffdu&\ufffd\x19\ufffd[\x17Z\ufffd*n",
		"\x00\x01abc",
		"abc\x7fdef",
		string([]byte{0xff, 0xfe, 0x41}), // 非法 UTF-8
	}
	for _, n := range bad {
		if !garbledName(n) {
			t.Errorf("应判为乱码: %q", n)
		}
	}
	good := []string{
		"相册备份",
		"IMG_20260816_215859.jpg",
		"2026-11 🎉 旅行",
		".vthumbs",
		"folder (1) [copy].tar.gz",
	}
	for _, n := range good {
		if garbledName(n) {
			t.Errorf("不应判为乱码: %q", n)
		}
	}
}
