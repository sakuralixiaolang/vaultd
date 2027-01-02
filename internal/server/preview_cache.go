package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// diskCache 是「解密后数据」的加密落盘缓存，缩略图和原图预览各用一份。
//
// 为什么不能直接把 /api/stream 改成 max-age：那样解密后的照片会以明文
// 落进 WebView 的 HTTP 缓存。这里仍然是 no-store，但网关自己把读到的内容
// 用主密钥派生的 AES-GCM 密钥重新加密后写到 App 私有目录，第二次打开同一张
// 照片只需本机解密，不再走云端。容量按 LRU 清理。
const (
	previewCacheLimit   = 512 << 20
	previewCacheMaxFile = 32 << 20
	// 缩略图是纯派生的，丢了能重算，容量给小一点；但必须落盘，
	// 否则每次冷启动都要把几百张原图重新下一次再解码。
	thumbCacheLimit   = 192 << 20
	thumbCacheMaxFile = 1 << 20
	// 两种缓存目录都放在 os.TempDir() 下：安卓上它已被指到 App 私有 files/tmp。
	cacheKindPreview = "preview-cache"
	cacheKindThumb   = "thumb-cache"
	// 视频分段缓存：播放/拖动看过的那几块（2MiB 一块）解密后加密落盘，
	// 再看同一段直接从本机读，不再走云端 Range。
	cacheKindVideo  = "video-cache"
	videoCacheLimit = 256 << 20
	videoChunkSize  = 2 << 20

	// 容量上限可由用户在「设置 → 外观 → 预览缓存」里调（MB）。
	cacheLimitMinMB = 32
	cacheLimitMaxMB = 8192
)

// cacheLimitBytes 把配置里的 MB 值换算成字节；没配过（0）或负数用默认值。
func cacheLimitBytes(mb int, def int64) int64 {
	if mb <= 0 {
		return def
	}
	return int64(mb) << 20
}

type diskCache struct {
	dir     string
	key     [32]byte
	max     int64
	maxFile int64
	mu      sync.Mutex
}

func newDiskCache(kind, masterKey string, limit, maxFile int64) *diskCache {
	dir := filepath.Join(os.TempDir(), kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	c := &diskCache{
		dir:     dir,
		key:     sha256.Sum256([]byte("vaultd-" + kind + ":" + masterKey)),
		max:     limit,
		maxFile: maxFile,
	}
	c.mu.Lock()
	c.pruneLocked()
	c.mu.Unlock()
	return c
}

func newPreviewCache(masterKey string, limit int64) *diskCache {
	return newDiskCache(cacheKindPreview, masterKey, limit, previewCacheMaxFile)
}

func newThumbCache(masterKey string, limit int64) *diskCache {
	return newDiskCache(cacheKindThumb, masterKey, limit, thumbCacheMaxFile)
}

// newVideoCache 的 maxFile 就是块大小：一块刚好 2MiB，不会超。
func newVideoCache(masterKey string, limit int64) *diskCache {
	return newDiskCache(cacheKindVideo, masterKey, limit, videoChunkSize)
}

// setLimit 调整容量上限；调小后立即按 LRU 淘汰到上限的 90% 以内。
func (c *diskCache) setLimit(limit int64) {
	if c == nil || limit <= 0 {
		return
	}
	c.mu.Lock()
	c.max = limit
	c.pruneLocked()
	c.mu.Unlock()
}

func (c *diskCache) path(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:20])+".bin")
}

func (c *diskCache) get(key string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.path(key)
	f, err := os.Open(p)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, c.maxFile+64))
	if err != nil || len(b) < 13 {
		_ = os.Remove(p)
		return nil, false
	}
	plain, err := c.open(b)
	if err != nil {
		_ = os.Remove(p)
		return nil, false
	}
	// 访问时间即 LRU 顺序，不额外维护索引。
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return plain, true
}

func (c *diskCache) open(sealed []byte) ([]byte, error) {
	block, err := aes.NewCipher(c.key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(sealed) < gcm.NonceSize() {
		return nil, io.ErrUnexpectedEOF
	}
	return gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], nil)
}

func (c *diskCache) put(key string, data []byte) {
	if c == nil || len(data) == 0 || int64(len(data)) > c.maxFile {
		return
	}
	block, err := aes.NewCipher(c.key[:])
	if err != nil {
		return
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return
	}
	sealed := gcm.Seal(nonce, nonce, data, nil)

	c.mu.Lock()
	defer c.mu.Unlock()
	tmp, err := os.CreateTemp(c.dir, ".put-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(sealed); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return
	}
	if err := os.Rename(name, c.path(key)); err != nil {
		_ = os.Remove(name)
		return
	}
	c.pruneLocked()
}

func (c *diskCache) pruneLocked() {
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type item struct {
		path string
		at   time.Time
		size int64
	}
	var items []item
	var total int64
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".bin") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{filepath.Join(c.dir, e.Name()), info.ModTime(), info.Size()})
		total += info.Size()
	}
	if total <= c.max {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].at.Before(items[j].at) })
	target := c.max * 9 / 10
	for _, it := range items {
		if total <= target {
			break
		}
		if err := os.Remove(it.path); err == nil {
			total -= it.size
		}
	}
}

// drop 删除一条坏数据（解密失败、基准图解不开），下次重新生成。
func (c *diskCache) drop(key string) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	err := os.Remove(c.path(key))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (c *diskCache) stats() (bytes, files, limit int64) {
	if c == nil {
		return 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		return 0, 0, c.max
	}
	var total int64
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".bin") {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
			files++
		}
	}
	return total, files, c.max
}

func (c *diskCache) clear() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ents, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	var first error
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".bin") {
			continue
		}
		if err := os.Remove(filepath.Join(c.dir, e.Name())); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func previewKey(remote string, size int64, mtime time.Time) string {
	return remote + "|" + strconv.FormatInt(size, 10) + "|" + strconv.FormatInt(mtime.UnixNano(), 10)
}

func isPreviewImage(remote string) bool {
	switch strings.ToLower(filepath.Ext(remote)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".heic", ".heif", ".avif":
		return true
	}
	return false
}
