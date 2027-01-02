package server

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"vaultd/internal/vault"
)

// 批量下载（多选 → 打包 zip 流式下载）。
//
// 为什么分两步：安卓的下载靠 WebView 的 DownloadListener 接住一个 <a href> 下载链接，
// 只能是短的 GET URL；而多选可能是几百个长中文路径，塞不进 URL。所以先 POST
// 把选中项展开成文件清单存进内存（30 分钟过期），拿一个短 id，再 GET 流式打包。
const (
	zipPlanTTL      = 30 * time.Minute
	zipPlanMaxPaths = 2000  // 一次最多选多少个顶层条目
	zipPlanMaxItems = 20000 // 展开后文件总数上限
	zipMaxDepth     = 12    // 目录递归深度上限
)

type zipItem struct {
	remote string
	name   string // zip 里的路径（解密后的原名，'/' 分隔）
	size   int64
	mod    time.Time
}

type zipPlan struct {
	name    string
	items   []zipItem
	bytes   int64
	expires time.Time
}

type zipReqItem struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
}

// handleDownloadZip：POST 建打包计划；GET ?id= 流式下载。
// 同一个 id 在有效期内可以重复 GET：安卓 WebView 处理 <a download> 时会先自己
// 发一次请求（实测一次点击会打两条 GET /api/download/zip），如果链接一次性作废，
// 真正落盘下载的那次就只剩 500「已失效」了；也顺便让断线后重试成为可能。
func (s *Server) handleDownloadZip(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.handleZipPlan(w, r)
	case http.MethodGet:
		s.handleZipStream(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleZipPlan(w http.ResponseWriter, r *http.Request) {
	s.waitReady(r.Context())
	v, err := s.needVault()
	if err != nil {
		writeErr(w, err)
		return
	}
	var req struct {
		Items []zipReqItem `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, errors.New("参数不是有效的 JSON"))
		return
	}
	if len(req.Items) == 0 {
		writeErr(w, errors.New("还没有选中任何文件"))
		return
	}
	if len(req.Items) > zipPlanMaxPaths {
		writeErr(w, fmt.Errorf("一次最多选 %d 项", zipPlanMaxPaths))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	plan, err := buildZipPlan(ctx, v, req.Items)
	if err != nil {
		writeErr(w, err)
		return
	}
	id := randomPlanID()
	s.zipMu.Lock()
	if s.zipPlans == nil {
		s.zipPlans = map[string]*zipPlan{}
	}
	now := time.Now()
	for k, p := range s.zipPlans {
		if now.After(p.expires) {
			delete(s.zipPlans, k)
		}
	}
	s.zipPlans[id] = plan
	s.zipMu.Unlock()
	writeJSON(w, map[string]any{
		"id":    id,
		"name":  plan.name,
		"files": len(plan.items),
		"bytes": plan.bytes,
	})
}

// buildZipPlan 把选中的条目展开成待打包文件清单：文件直接用，文件夹递归进去
// （zip 里保留「文件夹名/相对路径」），跳过内部缩略图目录与主密钥对不上时的乱码名。
func buildZipPlan(ctx context.Context, v *vault.Vault, reqs []zipReqItem) (*zipPlan, error) {
	plan := &zipPlan{name: "vaultd-" + time.Now().Format("20060102-150405") + ".zip", expires: time.Now().Add(zipPlanTTL)}
	used := map[string]bool{}
	seen := map[string]bool{}
	add := func(remote, name string, size int64, mod time.Time) {
		name = uniqueZipName(name, used)
		used[name] = true
		plan.items = append(plan.items, zipItem{remote: remote, name: name, size: size, mod: mod})
		plan.bytes += size
	}
	var walk func(remote, prefix string, depth int)
	walk = func(remote, prefix string, depth int) {
		if depth > zipMaxDepth || len(plan.items) >= zipPlanMaxItems {
			return
		}
		ents, err := v.List(ctx, remote)
		if err != nil {
			log.Printf("批量下载：遍历目录失败 %s: %v", remote, err)
			return
		}
		for _, e := range ents {
			if e.Name == vthumbDir || garbledName(e.Name) {
				continue
			}
			n := prefix + "/" + safeZipPart(e.Name)
			if e.Dir {
				walk(e.Path, n, depth+1)
				continue
			}
			if len(plan.items) >= zipPlanMaxItems {
				return
			}
			add(e.Path, n, e.Size, e.ModTime)
		}
	}
	for _, it := range reqs {
		if len(plan.items) >= zipPlanMaxItems {
			break
		}
		p := path.Clean("/" + strings.ReplaceAll(it.Path, "\\", "/"))
		rawBase := path.Base(p)
		if rawBase == "" || rawBase == "." || rawBase == ".." || rawBase == "/" || seen[p] {
			continue
		}
		base := safeZipPart(rawBase)
		seen[p] = true
		if it.Dir {
			walk(p, base, 0)
			continue
		}
		o, err := v.Stat(ctx, p)
		if err != nil {
			log.Printf("批量下载：跳过无法读取的文件 %s: %v", p, err)
			continue
		}
		add(p, base, o.Size(), o.ModTime(ctx))
	}
	if len(plan.items) == 0 {
		return nil, errors.New("选中的内容里没有可下载的文件")
	}
	return plan, nil
}

func (s *Server) handleZipStream(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, errors.New("缺少 id"))
		return
	}
	s.zipMu.Lock()
	plan := s.zipPlans[id]
	s.zipMu.Unlock()
	if plan == nil || time.Now().After(plan.expires) {
		writeErr(w, errors.New("下载链接已失效，请回到列表重新点「下载」"))
		return
	}
	s.waitReady(r.Context())
	v, err := s.needVault()
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Hour)
	defer cancel()

	ascii := strings.Map(func(c rune) rune {
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return '_'
		}
		return c
	}, plan.name)
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s", ascii, url.PathEscape(plan.name)))
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	// Store（不压缩）：照片视频本来就是压缩格式，再压白耗 CPU；流式写，不落盘不占内存。
	zw := zip.NewWriter(w)
	var written int64
	for _, it := range plan.items {
		if r.Context().Err() != nil {
			log.Printf("批量下载：客户端中断（已写 %d/%d 个文件）", written, len(plan.items))
			return
		}
		if err := zipOneFile(ctx, zw, v, it); err != nil {
			// 响应头已经发出去了，没法再改状态码，只能记日志断流，客户端会看到 zip 不完整
			log.Printf("批量下载中断于 %s: %v", it.remote, err)
			return
		}
		written++
	}
	if err := zw.Close(); err != nil {
		log.Printf("批量下载收尾失败: %v", err)
	}
}

func zipOneFile(ctx context.Context, zw *zip.Writer, v *vault.Vault, it zipItem) error {
	rc, err := v.OpenFull(ctx, it.remote)
	if err != nil {
		return err
	}
	defer rc.Close()
	hdr := &zip.FileHeader{Name: it.name, Method: zip.Store}
	if !it.mod.IsZero() {
		hdr.Modified = it.mod
	}
	fw, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	n, err := io.Copy(fw, rc)
	if err != nil {
		return err
	}
	if it.size > 0 && n != it.size {
		log.Printf("批量下载：%s 大小与列表不符（列表 %d，实际读出 %d）", it.remote, it.size, n)
	}
	return nil
}

func randomPlanID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// safeZipPart 清洗单个路径分量：不允许出现路径分隔符、控制字符或 . / .. 这种会逃出解压目录的名字。
func safeZipPart(s string) string {
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	return s
}

// uniqueZipName 解决同名冲突（比如选了不同目录下同名的两个文件）：在扩展名前插 " (2)"。
func uniqueZipName(name string, used map[string]bool) string {
	if !used[name] {
		return name
	}
	dir, base := path.Split(name)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s%s (%d)%s", dir, stem, i, ext)
		if !used[cand] {
			return cand
		}
	}
}
