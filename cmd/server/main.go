// Command server 起一个本地图库检索服务：静态页面 + JSON API + 图片文件。
//
// 前端资源全部编进二进制，索引落在数据目录里，因此运行时只需要一个可执行文件。
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/qzddmyc/LocalPixSeek-go/internal/pixseek"
	"github.com/qzddmyc/LocalPixSeek-go/web"
)

const (
	defaultPort = "8617"
	defaultHost = "127.0.0.1"

	// maxUploadBytes 是上传 / 检索图片的体积上限，比入库上限多留一点 multipart 开销。
	maxUploadBytes = pixseek.DefaultMaxBytes + 2*1024*1024
	// maxJSONBytes 是其它 JSON 请求体的上限。
	maxJSONBytes = 1 * 1024 * 1024
	// maxFormMemory 是 multipart 解析时留在内存里的上限，超出的部分自动落临时文件。
	maxFormMemory = 8 * 1024 * 1024
)

type app struct {
	service *pixseek.Service
}

func main() {
	// 库目录单独放在 data/badger，data/ 留作图库外层，日后要加导出、快照之类的
	// 旁路文件时不必挪动 Badger 那一堆文件名固定的文件。
	dataDir := envOr("LOCALPIXSEEK_DATA", "./data/badger")

	service, err := pixseek.NewService(dataDir)
	if err != nil {
		log.Fatalf("初始化服务失败：%v", err)
	}
	defer func() {
		if err := service.Close(); err != nil {
			log.Printf("关闭存储失败：%v", err)
		}
	}()
	application := &app{service: service}

	address := net.JoinHostPort(envOr("LOCALPIXSEEK_HOST", defaultHost), envOr("LOCALPIXSEEK_PORT", defaultPort))
	log.Printf("LocalPixSeek 已启动：http://%s", address)
	log.Printf("存储目录：%s", service.DB.Dir)
	log.Printf("图片与索引都存在这个 Badger 库里，备份图库就是拷贝这个目录")

	server := &http.Server{Addr: address, Handler: application.routes()}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("监听 %s 失败：%v", address, err)
	}
}

// routes 装配全部路由。模式里的方法前缀让「同路径不同方法」自动分流。
func (a *app) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("GET /api/images", a.handleImages)
	mux.HandleFunc("POST /api/images", a.handleUpload)
	mux.HandleFunc("DELETE /api/images/{name}", a.handleDelete)
	mux.HandleFunc("GET /images/{name}", a.handleImageFile)
	mux.HandleFunc("GET /api/index/progress", a.handleIndexProgress)
	mux.HandleFunc("POST /api/index", a.handleIndex)
	mux.HandleFunc("POST /api/search", a.handleSearch)
	mux.HandleFunc("POST /api/search-text", a.handleSearchText)
	mux.HandleFunc("POST /api/describe", a.handleDescribe)
	mux.HandleFunc("POST /api/generate", a.handleGenerate)

	// 兜底交给内嵌的静态资源；/images/{name} 比 / 更具体，优先级更高
	mux.Handle("GET /", http.FileServerFS(web.Files))
	return mux
}

/* ---------------------------------------------------------------- 路由 */

func (a *app) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.service.Status())
}

func (a *app) handleImages(w http.ResponseWriter, r *http.Request) {
	items := a.service.Images()
	if items == nil {
		items = []pixseek.ImageItem{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": 1, "images": items})
}

func (a *app) handleUpload(w http.ResponseWriter, r *http.Request) {
	form, err := parseUpload(w, r, maxUploadBytes)
	if err != nil {
		writeError(w, err)
		return
	}
	defer form.RemoveAll()

	data, fileName, err := readFormFile(form, "file")
	if err != nil {
		writeError(w, err)
		return
	}

	result, err := a.service.SaveLibraryImage(data, fileName, firstValue(form.Value, nil, "description"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *app) handleDelete(w http.ResponseWriter, r *http.Request) {
	result, err := a.service.DeleteImage(r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *app) handleImageFile(w http.ResponseWriter, r *http.Request) {
	name := pixseek.SafeFileName(r.PathValue("name"))
	if !pixseek.IsLibraryFileName(name) {
		http.NotFound(w, r)
		return
	}
	data, mtimeMs, found := pixseek.ReadImageBytes(a.service.DB, name)
	if !found {
		http.NotFound(w, r)
		return
	}

	contentType, ok := pixseek.ExtToMime[strings.ToLower(filepath.Ext(name))]
	if !ok {
		contentType = "application/octet-stream"
	}
	w.Header().Set("content-type", contentType)
	w.Header().Set("cache-control", "public, max-age=60")
	http.ServeContent(w, r, name, time.UnixMilli(mtimeMs), bytes.NewReader(data))
}

func (a *app) handleIndex(w http.ResponseWriter, r *http.Request) {
	wait := r.URL.Query().Get("wait") == "1"
	start := a.service.StartIndex(wait)
	if start.Started && start.Running {
		// 任务在后台跑，前端继续轮询 /api/index/progress
		writeJSON(w, http.StatusAccepted, start)
		return
	}
	writeJSON(w, http.StatusOK, start)
}

func (a *app) handleIndexProgress(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"job": a.service.IndexProgress()})
}

func (a *app) handleDescribe(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	if err := decodeJSON(w, r, maxJSONBytes, &payload); err != nil {
		writeError(w, err)
		return
	}
	result, err := a.service.DescribeImage(payload.ID, payload.Text)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *app) handleGenerate(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Seed any `json:"seed"`
		Hue  any `json:"hue"`
		Size any `json:"size"`
	}
	if err := decodeJSON(w, r, maxJSONBytes, &payload); err != nil {
		writeError(w, err)
		return
	}
	result, err := a.service.GenerateTestImage(payload.Seed, payload.Hue, payload.Size)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *app) handleSearch(w http.ResponseWriter, r *http.Request) {
	query, limit, minScore, err := readSearchRequest(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := a.service.Search(query, limit, minScore)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *app) handleSearchText(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Text     string   `json:"text"`
		Limit    *int     `json:"limit"`
		MinScore *float64 `json:"minScore"`
	}
	if err := decodeJSON(w, r, maxJSONBytes, &payload); err != nil {
		writeError(w, err)
		return
	}
	result, err := a.service.SearchText(payload.Text, payload.Limit, payload.MinScore)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

/* ------------------------------------------------------------ 请求解析 */

// readSearchRequest 接受三种提交方式：multipart（页面默认）、JSON、以及裸图片字节。
func readSearchRequest(w http.ResponseWriter, r *http.Request) ([]byte, *int, *float64, error) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("content-type"))

	switch mediaType {
	case "multipart/form-data":
		form, err := parseUpload(w, r, maxUploadBytes)
		if err != nil {
			return nil, nil, nil, err
		}
		defer form.RemoveAll()

		data, _, err := readFormFile(form, "file")
		if err != nil {
			return nil, nil, nil, err
		}
		limit, err := parseLimit(firstValue(form.Value, r.URL.Query(), "limit"))
		if err != nil {
			return nil, nil, nil, err
		}
		minScore, err := parseMinScore(firstValue(form.Value, r.URL.Query(), "minScore"))
		if err != nil {
			return nil, nil, nil, err
		}
		return data, limit, minScore, nil

	case "application/json":
		var payload struct {
			Image    string   `json:"image"`
			DataURL  string   `json:"dataUrl"`
			Limit    *int     `json:"limit"`
			MinScore *float64 `json:"minScore"`
		}
		if err := decodeJSON(w, r, maxUploadBytes, &payload); err != nil {
			return nil, nil, nil, err
		}
		encoded := strings.TrimSpace(payload.Image)
		if encoded == "" {
			encoded = strings.TrimSpace(payload.DataURL)
		}
		if encoded == "" {
			return nil, nil, nil, &pixseek.StatusError{Code: 400, Message: "缺少查询图：请提供 image 或 dataUrl"}
		}
		if comma := strings.Index(encoded, ","); strings.HasPrefix(encoded, "data:") && comma >= 0 {
			encoded = encoded[comma+1:]
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, nil, nil, &pixseek.StatusError{Code: 400, Message: "查询图的 base64 无法解码"}
		}
		limit, err := parseLimit(r.URL.Query().Get("limit"))
		if err != nil {
			return nil, nil, nil, err
		}
		minScore, err := parseMinScore(r.URL.Query().Get("minScore"))
		if err != nil {
			return nil, nil, nil, err
		}
		return data, limit, minScore, nil

	default:
		data, err := readBody(w, r, maxUploadBytes)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(data) == 0 {
			return nil, nil, nil, &pixseek.StatusError{Code: 400, Message: "请求体里没有图片内容"}
		}
		limit, err := parseLimit(r.URL.Query().Get("limit"))
		if err != nil {
			return nil, nil, nil, err
		}
		minScore, err := parseMinScore(r.URL.Query().Get("minScore"))
		if err != nil {
			return nil, nil, nil, err
		}
		return data, limit, minScore, nil
	}
}

// parseUpload 把请求体按 multipart 解析；超过上限时返回 413 而不是泛泛的 400。
func parseUpload(w http.ResponseWriter, r *http.Request, limit int64) (*multipart.Form, error) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := r.ParseMultipartForm(maxFormMemory); err != nil {
		if tooLarge(err) {
			return nil, tooLargeError(limit)
		}
		return nil, &pixseek.StatusError{Code: 400, Message: "无法解析上传的表单：" + err.Error()}
	}
	return r.MultipartForm, nil
}

// readFormFile 读出表单里的一个文件字段。
func readFormFile(form *multipart.Form, field string) ([]byte, string, error) {
	files := form.File[field]
	if len(files) == 0 {
		return nil, "", &pixseek.StatusError{Code: 400, Message: "缺少文件字段：" + field}
	}
	header := files[0]
	file, err := header.Open()
	if err != nil {
		return nil, "", &pixseek.StatusError{Code: 400, Message: "无法读取上传的文件"}
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, "", &pixseek.StatusError{Code: 400, Message: "上传的文件读取失败：" + err.Error()}
	}
	if len(data) == 0 {
		return nil, "", &pixseek.StatusError{Code: 400, Message: "上传的文件是空的"}
	}
	return data, header.Filename, nil
}

// readBody 读请求体，并在超出上限时统一转成 413。
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	body := http.MaxBytesReader(w, r.Body, limit)
	data, err := io.ReadAll(body)
	if err != nil {
		if tooLarge(err) {
			return nil, tooLargeError(limit)
		}
		return nil, &pixseek.StatusError{Code: 400, Message: "请求体读取失败：" + err.Error()}
	}
	return data, nil
}

// decodeJSON 读 JSON 请求体并解码到 target。
//
// 用 UseNumber 保留数字原文，让「1.5」「"12"」这类输入走与前端一致的校验路径。
func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, target any) error {
	data, err := readBody(w, r, limit)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return &pixseek.StatusError{Code: 400, Message: "请求体不是合法的 JSON"}
	}
	return nil
}

// firstValue 优先取表单里的值，其次取 query 参数。
func firstValue(form map[string][]string, query url.Values, key string) string {
	if values, ok := form[key]; ok && len(values) > 0 {
		return values[0]
	}
	return query.Get(key)
}

// parseLimit 解析返回上限；留空返回 nil，由服务层取默认值。
func parseLimit(text string) (*int, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	value, err := strconv.Atoi(text)
	if err != nil {
		return nil, &pixseek.StatusError{Code: 400, Message: "返回上限必须是整数"}
	}
	if value < 1 || value > pixseek.MaxSearchLimit {
		return nil, &pixseek.StatusError{
			Code:    400,
			Message: fmt.Sprintf("返回上限需在 1–%d 之间", pixseek.MaxSearchLimit),
		}
	}
	return &value, nil
}

// parseMinScore 解析最低阈值；留空返回 nil。
func parseMinScore(text string) (*float64, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
		return nil, &pixseek.StatusError{Code: 400, Message: "最低阈值需在 0–1 之间"}
	}
	return &value, nil
}

/* ---------------------------------------------------------------- 应答 */

// writeJSON 输出 JSON；API 一律 no-store，避免浏览器缓存索引状态。
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("cache-control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("写出响应失败：%v", err)
	}
}

// writeError 把业务错误的 HTTP 状态码透出去，未知错误一律 500。
func writeError(w http.ResponseWriter, err error) {
	var statusErr *pixseek.StatusError
	code := http.StatusInternalServerError
	if errors.As(err, &statusErr) {
		code = statusErr.Code
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// tooLarge 判断这个 error 是否来自 MaxBytesReader。
func tooLarge(err error) bool {
	var maxBytes *http.MaxBytesError
	return errors.As(err, &maxBytes)
}

// tooLargeError 构造统一的上传超限错误。
func tooLargeError(limit int64) error {
	return &pixseek.StatusError{
		Code:    413,
		Message: fmt.Sprintf("请求体超过 %dMB 上限", limit/1024/1024),
	}
}

// envOr 读环境变量，没设就用默认值。
func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
