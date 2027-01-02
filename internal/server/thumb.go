package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"vaultd/internal/vault"
)

const (
	// 超过这个大小的图片不做缩略图（解码要整包进内存，手机上不划算）
	maxThumbSrc = 24 << 20
	// 落盘只存这一种宽度，网格 400 / 列表 120 都从它缩，一张图只解码一次。
	thumbBase      = 512
	thumbQuality   = 78
	thumbMaxAge    = 10 * time.Minute
	thumbMaxMem    = 48 << 20
	thumbMaxNum    = 600
	thumbCacheTime = 90 * time.Second
	// 视频首帧由手机端 WebView 抽帧后 POST 上来，统一存 320px 的 JPEG。
	thumbFrameSize = 320
	thumbFrameMax  = 512 << 10
)

var errThumbUnsupported = errors.New("这个格式暂不支持生成缩略图")

type thumbEntry struct {
	data []byte
	at   time.Time
}

type thumbCall struct {
	done chan struct{}
	data []byte
	err  error
}

// 缩略图内存层只是热数据的前置缓存，落盘那层（s.thumbs）才是让冷启动不重算的关键。
var thumbStore = struct {
	sync.Mutex
	items    map[string]*thumbEntry
	inflight map[string]*thumbCall
	bytes    int
}{
	items:    map[string]*thumbEntry{},
	inflight: map[string]*thumbCall{},
}

// 解码 + 缩放是纯 CPU 活，同时跑十几个会把手机核全占满、还把内存顶穿
// （一张 12MP 图解码出来就是 48MB）。限流到 2–3 个，剩下的排队。
var thumbWorkers = make(chan struct{}, thumbWorkerCount())

func thumbWorkerCount() int {
	n := runtime.NumCPU() / 2
	if n < 1 {
		n = 1
	}
	if n > 3 {
		n = 3
	}
	return n
}

func thumbExtOK(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
		return true
	}
	return false
}

func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	remote := r.URL.Query().Get("path")
	if remote == "" {
		writeErr(w, errors.New("缺少 path"))
		return
	}
	isVid := isVideoFile(remote)
	if !thumbExtOK(remote) && !isVid {
		writeThumbStatus(w, http.StatusUnsupportedMediaType, errThumbUnsupported)
		return
	}
	want := 360
	if v := r.URL.Query().Get("w"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			want = n
		}
	}
	if want < 64 {
		want = 64
	}
	if want > 1024 {
		want = 1024
	}

	s.waitReady(r.Context())
	v, err := s.needVault()
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	// 大小/时间先查 statMemo（列表刚播种过），命中缓存时不用先向云端 Stat。
	size, mt, err := s.statInfo(ctx, v, remote)
	if err != nil {
		writeErr(w, fmt.Errorf("对象不存在: %w", err))
		return
	}
	// 键里不带宽度：同一张原图只解码一次，其余宽度都从基准图缩。
	base := previewKey(strings.Trim(remote, "/"), size, mt)
	if isVid {
		// 视频首帧是手机端抽的（POST /api/thumb/frame 存进来），这里只查有没有现成的。
		s.serveVideoFrame(w, base, want)
		return
	}
	if size > maxThumbSrc {
		writeThumbStatus(w, http.StatusRequestEntityTooLarge, errors.New("图片太大，不生成缩略图"))
		return
	}
	outKey := base + "|" + strconv.Itoa(want)
	buildW := thumbBase
	if want > thumbBase {
		buildW = want // 超大图不落盘，属于少数情况
	}

	if data, ok := thumbGet(outKey); ok {
		serveThumb(w, data)
		return
	}

	// 先看落盘基准图：命中就不用再碰云端，512→400 只是本机几十毫秒的活。
	if want <= thumbBase && s.thumbs != nil {
		if raw, ok := s.thumbs.get(base); ok {
			data, err := scaleExisting(raw, want)
			if err == nil {
				thumbPut(outKey, data)
				serveThumb(w, data)
				return
			}
			// 基准图坏了就删掉重新生成
			_ = s.thumbs.drop(base)
		}
	}

	// 同步时顺手传上来的 512px 小图：下 40KB 就够，不用为了缩略图把原图拉一遍。
	if want <= thumbBase {
		if raw, err := s.readVThumb(ctx, v, remote); err == nil {
			if s.thumbs != nil {
				s.thumbs.put(base, raw)
			}
			if data, serr := scaleExisting(raw, want); serr == nil {
				thumbPut(outKey, data)
				serveThumb(w, data)
				return
			}
		}
	}

	buildKey := base + "|" + strconv.Itoa(buildW)
	raw, err := s.thumbBuildOnce(ctx, v, remote, buildKey, buildW)
	if err != nil {
		writeErr(w, err)
		return
	}
	if buildW == thumbBase && s.thumbs != nil {
		s.thumbs.put(base, raw)
	}

	data := raw
	if want < buildW {
		if d, err := scaleExisting(raw, want); err == nil {
			data = d
		}
	}
	thumbPut(outKey, data)
	serveThumb(w, data)
}

// thumbBuildOnce 让同一张图的并发请求只解码一次，其余等待结果。
// 外面再套一层 worker 限流，控制真正的 CPU 占用。
func (s *Server) thumbBuildOnce(ctx context.Context, v *vault.Vault, remote, buildKey string, buildW int) ([]byte, error) {
	thumbStore.Lock()
	if c, ok := thumbStore.inflight[buildKey]; ok {
		thumbStore.Unlock()
		select {
		case <-c.done:
			return c.data, c.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c := &thumbCall{done: make(chan struct{})}
	thumbStore.inflight[buildKey] = c
	thumbStore.Unlock()

	select {
	case thumbWorkers <- struct{}{}:
		c.data, c.err = buildThumb(ctx, v, remote, buildW)
		<-thumbWorkers
	case <-ctx.Done():
		c.err = ctx.Err()
	}
	close(c.done)

	thumbStore.Lock()
	delete(thumbStore.inflight, buildKey)
	thumbStore.Unlock()
	return c.data, c.err
}

func buildThumb(ctx context.Context, v *vault.Vault, remote string, want int) ([]byte, error) {
	rc, err := v.OpenFull(ctx, remote)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	// 只读一次，边读边攒：解码器和内存都只碰这一份。
	raw, err := io.ReadAll(io.LimitReader(rc, maxThumbSrc+1))
	if err != nil {
		return nil, err
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, errThumbUnsupported
	}
	b := src.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return nil, errThumbUnsupported
	}
	// 原图本来就比目标窄：直接按原样重编码，别放大
	if b.Dx() <= want {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: 85}); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	h := int(float64(b.Dy())*float64(want)/float64(b.Dx()) + 0.5)
	if h < 1 {
		h = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, want, h))
	// 大比例缩小时 ApproxBiLinear 会做区域平均，画质和 CatmullRom 肉眼分不出来，
	// 但 12MP 图实测从 512ms 掉到 6ms —— 手机上就是从「等十秒」变成「秒出」。
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: thumbQuality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// scaleExisting 从已经缓存好的基准图缩出更小的尺寸，不再碰云端。
func scaleExisting(raw []byte, want int) ([]byte, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errThumbUnsupported
	}
	if cfg.Width <= want {
		return raw, nil
	}
	src, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	h := int(float64(b.Dy())*float64(want)/float64(b.Dx()) + 0.5)
	if h < 1 {
		h = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, want, h))
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: thumbQuality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// 缩略图不是核心能力：格式不支持/图太大用 415/413 明确表达，让前端直接退回图标
func writeThumbStatus(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok": false, "code": "THUMB_UNAVAILABLE", "message": err.Error(), "retryable": false,
	})
}

func serveThumb(w http.ResponseWriter, data []byte) {
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("Cache-Control", fmt.Sprintf("private, max-age=%d", int(thumbCacheTime.Seconds())))
	_, _ = w.Write(data)
}

// serveVideoFrame 返回已缓存的视频首帧：内存 → 缩略图磁盘缓存 → 都没有就 415，
// 让前端知道该抽帧了（抽到后会 POST /api/thumb/frame 存回来）。
func (s *Server) serveVideoFrame(w http.ResponseWriter, base string, want int) {
	frameKey := base + "|vframe"
	outKey := frameKey + "|" + strconv.Itoa(want)
	if data, ok := thumbGet(outKey); ok {
		serveThumb(w, data)
		return
	}
	if s.thumbs != nil {
		if raw, ok := s.thumbs.get(frameKey); ok {
			data := raw
			if want < thumbFrameSize {
				if d, err := scaleExisting(raw, want); err == nil {
					data = d
				}
			}
			thumbPut(outKey, data)
			serveThumb(w, data)
			return
		}
	}
	writeThumbStatus(w, http.StatusUnsupportedMediaType, errors.New("视频首帧还没抽过"))
}

// handleThumbFrame 存下手机端抽好的视频首帧 JPEG。走同一份缩略图磁盘缓存
// （LRU、容量上限与缩略图共用），重进目录/冷启动/重开视频都不用重新抽帧。
func (s *Server) handleThumbFrame(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	remote := r.URL.Query().Get("path")
	if remote == "" || !isVideoFile(remote) {
		writeErr(w, errors.New("只接受视频路径"))
		return
	}
	s.waitReady(r.Context())
	v, err := s.needVault()
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	size, mt, err := s.statInfo(ctx, v, remote)
	if err != nil {
		writeErr(w, fmt.Errorf("对象不存在: %w", err))
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, thumbFrameMax+1))
	if err != nil || len(data) < 4 || len(data) > thumbFrameMax || data[0] != 0xFF || data[1] != 0xD8 {
		writeErr(w, errors.New("帧数据不是有效的 JPEG 或超过大小上限"))
		return
	}
	base := previewKey(strings.Trim(remote, "/"), size, mt)
	if s.thumbs != nil {
		s.thumbs.put(base+"|vframe", data)
	}
	thumbPut(base+"|vframe|"+strconv.Itoa(thumbFrameSize), data)
	writeJSON(w, map[string]any{"ok": true, "bytes": len(data)})
}

func thumbGet(key string) ([]byte, bool) {
	thumbStore.Lock()
	defer thumbStore.Unlock()
	e, ok := thumbStore.items[key]
	if !ok {
		return nil, false
	}
	if time.Since(e.at) > thumbMaxAge {
		thumbStore.bytes -= len(e.data)
		delete(thumbStore.items, key)
		return nil, false
	}
	return e.data, true
}

func thumbPut(key string, data []byte) {
	thumbStore.Lock()
	defer thumbStore.Unlock()
	thumbPutLocked(key, data)
}

// thumbPutLocked 需要调用方持锁：按时间淘汰最旧的，兜住内存上限。
func thumbPutLocked(key string, data []byte) {
	if _, ok := thumbStore.items[key]; ok {
		return
	}
	for len(thumbStore.items) >= thumbMaxNum || (thumbStore.bytes+len(data) > thumbMaxMem && len(thumbStore.items) > 0) {
		var oldestKey string
		var oldest time.Time
		for k, e := range thumbStore.items {
			if oldest.IsZero() || e.at.Before(oldest) {
				oldestKey, oldest = k, e.at
			}
		}
		if oldestKey == "" {
			break
		}
		thumbStore.bytes -= len(thumbStore.items[oldestKey].data)
		delete(thumbStore.items, oldestKey)
	}
	thumbStore.items[key] = &thumbEntry{data: data, at: time.Now()}
	thumbStore.bytes += len(data)
}