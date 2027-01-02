package server

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"vaultd/internal/vault"
)

// 视频分段缓存。
//
// 视频播放/拖动时浏览器发的是 Range 请求，每拖一次都要走一次云端 OpenRange
// （139 上一次就是几百毫秒到几秒）。这里按 2MiB 把明文切成块：命中本机
// video-cache 的块直接切出请求区间返回；没命中的整块向云端要一次并顺手落盘
// （AES-GCM 加密，和原图/缩略图同一套 diskCache），于是同一段再看、拖回已经
// 缓冲过的位置、重开同一个视频，都不用再等云端。

type videoChunkCall struct {
	done chan struct{}
	data []byte
	err  error
}

// 同一块的并发请求（播放器拖动时经常同时发好几条 Range）只向云端取一次。
var videoChunkInflight = struct {
	sync.Mutex
	m map[string]*videoChunkCall
}{m: map[string]*videoChunkCall{}}

// isVideoFile 判断是不是 <video> 能直接播的格式（和前端 EXT_VIDEO 对齐）。
func isVideoFile(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".m4v", ".mkv", ".mov", ".webm", ".avi":
		return true
	}
	return false
}

// writeVideoRange 逐块吐出 [start, end]，调用前已写好 206 头和 Content-Length。
func (s *Server) writeVideoRange(w http.ResponseWriter, r *http.Request, v *vault.Vault, remote string, size int64, mt time.Time, start, end int64) {
	keyBase := previewKey(remote, size, mt) + "|v|"
	pos := start
	for pos <= end {
		if r.Context().Err() != nil {
			return
		}
		ci := pos / videoChunkSize
		cs := ci * videoChunkSize
		ce := cs + videoChunkSize - 1
		if ce > size-1 {
			ce = size - 1
		}
		data, err := s.videoChunk(v, keyBase+strconv.FormatInt(ci, 10), remote, cs, ce)
		if err != nil {
			// 响应头已经发出去了，没法再改状态码：只能断流记日志，
			// 客户端会当作读取失败，自己重新发 Range。
			log.Printf("视频分段读取失败 %s [%d-%d]: %v", remote, cs, ce, err)
			return
		}
		hi := ce
		if end < hi {
			hi = end
		}
		rel := int(pos - cs)
		n := int(hi - pos + 1)
		if rel < 0 || n <= 0 || rel+n > len(data) {
			return
		}
		if _, err := w.Write(data[rel : rel+n]); err != nil {
			return
		}
		pos = hi + 1
	}
}

// videoChunk 返回第 ci 块（明文 [cs, ce] 闭区间）的完整数据：先看缓存，
// 再看有没有别人正在取，都没有才向云端 OpenRange 一次。
func (s *Server) videoChunk(v *vault.Vault, key, remote string, cs, ce int64) ([]byte, error) {
	want := int(ce - cs + 1)
	if data, ok := s.vcache.get(key); ok && len(data) == want {
		return data, nil
	}
	videoChunkInflight.Lock()
	if c, ok := videoChunkInflight.m[key]; ok {
		videoChunkInflight.Unlock()
		<-c.done
		return c.data, c.err
	}
	c := &videoChunkCall{done: make(chan struct{})}
	videoChunkInflight.m[key] = c
	videoChunkInflight.Unlock()

	// 共享的云端读取不跟某一个客户端请求的 ctx 走：可能还有别人在等这一块，
	// 发起者中途取消不能把其他等待者一起带崩；读到了照样进缓存。
	fctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	rc, err := v.OpenRange(fctx, remote, cs, ce)
	if err == nil {
		var buf bytes.Buffer
		buf.Grow(want)
		_, err = io.Copy(&buf, io.LimitReader(rc, int64(want)))
		rc.Close()
		if err == nil {
			if buf.Len() != want {
				err = io.ErrUnexpectedEOF
			} else {
				c.data = buf.Bytes()
				s.vcache.put(key, c.data)
			}
		}
	}
	cancel()

	c.err = err
	close(c.done)
	videoChunkInflight.Lock()
	delete(videoChunkInflight.m, key)
	videoChunkInflight.Unlock()
	return c.data, c.err
}
