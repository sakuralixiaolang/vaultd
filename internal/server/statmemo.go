package server

import (
	"context"
	"path"
	"strings"
	"time"

	"vaultd/internal/vault"
)

// statMemo：path → (大小, 修改时间) 的短期记忆。
//
// 缩略图和原图的本地缓存键都是 previewKey(路径|大小|修改时间)。以前每次请求
// 缩略图或原图，都要先向云端发一次 Stat 才能算出这个键——哪怕本机缓存早就有了，
// 也得先等一次 139 的网络往返（几百毫秒）。而列表接口本来就把每个条目的大小、
// 时间带回来了，顺手记在这里：进目录时的那次 List 之后，随后几十个缩略图请求
// 和点开原图全都直接命中，一次云端请求都不用发。
//
// 只信任短时间：上传 / 删除 / 移动会主动作废；超过 TTL 自然过期，重新问云端。
const (
	statMemoTTL = 10 * time.Minute
	statMemoMax = 50000
)

type statMemoEntry struct {
	size int64
	mt   time.Time
	at   time.Time
}

func (s *Server) memoRemember(remote string, size int64, mt time.Time) {
	key := memoPath(remote)
	if key == "" || mt.IsZero() {
		return
	}
	s.statMu.Lock()
	if s.statMemo == nil {
		s.statMemo = map[string]statMemoEntry{}
	}
	if len(s.statMemo) >= statMemoMax {
		s.statMemo = map[string]statMemoEntry{} // 极端情况：整表丢弃重建
	}
	s.statMemo[key] = statMemoEntry{size: size, mt: mt, at: time.Now()}
	s.statMu.Unlock()
}

func (s *Server) memoLookup(remote string) (int64, time.Time, bool) {
	key := memoPath(remote)
	if key == "" {
		return 0, time.Time{}, false
	}
	s.statMu.Lock()
	e, ok := s.statMemo[key]
	s.statMu.Unlock()
	if !ok || time.Since(e.at) > statMemoTTL {
		return 0, time.Time{}, false
	}
	return e.size, e.mt, true
}

// memoForget 作废某个路径及它下面所有子路径（上传 / 删除 / 移动后调用）。
func (s *Server) memoForget(remote string) {
	key := memoPath(remote)
	if key == "" {
		return
	}
	prefix := key + "/"
	s.statMu.Lock()
	for k := range s.statMemo {
		if k == key || strings.HasPrefix(k, prefix) {
			delete(s.statMemo, k)
		}
	}
	s.statMu.Unlock()
}

// memoClear 整表清空：换了配置/重建密文库（reload）时调用。
func (s *Server) memoClear() {
	s.statMu.Lock()
	s.statMemo = nil
	s.statMu.Unlock()
}

// memoPath 统一成 "/a/b" 形式（根目录返回 ""）。
func memoPath(remote string) string {
	p := path.Clean("/" + strings.ReplaceAll(strings.TrimSpace(remote), "\\", "/"))
	if p == "/" {
		return ""
	}
	return p
}

// statInfo 取对象的 (大小, 修改时间)：先查记忆，没有再问云端并记下。
// ctx 只用于真正发往云端的那次查询。
func (s *Server) statInfo(ctx context.Context, v *vault.Vault, remote string) (int64, time.Time, error) {
	if size, mt, ok := s.memoLookup(remote); ok {
		return size, mt, nil
	}
	size, mt, err := v.StatInfo(ctx, remote)
	if err != nil {
		return 0, time.Time{}, err
	}
	s.memoRemember(remote, size, mt)
	return size, mt, nil
}
