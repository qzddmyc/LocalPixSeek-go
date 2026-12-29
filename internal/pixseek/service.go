package pixseek

import (
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

/* ------------------------------------------------------------------ 服务 */

// Service 把图库目录与索引目录包成一组可直接给 HTTP 层调用的方法。
//
// 图库目录只放图片文件，索引目录放三份 JSON：图片索引、文本索引、描述。
// 这样图库始终是干净的「只有图片」，备份图片不需要带上索引。
type Service struct {
	LibraryDir string
	DataDir    string

	mu   sync.Mutex
	job  IndexJob
	done chan struct{}
}

// NewService 建一个服务实例并确保两个目录存在。
func NewService(libraryDir, dataDir string) (*Service, error) {
	service := &Service{LibraryDir: libraryDir, DataDir: dataDir, job: IndexJob{Phase: "idle"}}
	if err := EnsureDir(libraryDir); err != nil {
		return nil, err
	}
	if err := EnsureDir(dataDir); err != nil {
		return nil, err
	}
	return service, nil
}

// EnsureDir 建目录（已存在不算错）。
func EnsureDir(dir string) error {
	return os.MkdirAll(dir, 0o755)
}

/* ------------------------------------------------------------- 索引任务 */

// IndexJob 是建索引任务的对外状态。
//
// 建索引是 CPU + IO 密集的，同步跑会让上传等请求全部排队，
// 所以一律「后台跑 + 前端轮询进度」，`POST /api/index?wait=1` 只是多等一会儿。
type IndexJob struct {
	Running    bool         `json:"running"`
	StartedAt  *int64       `json:"startedAt"`
	FinishedAt *int64       `json:"finishedAt"`
	Phase      string       `json:"phase"`
	Done       int          `json:"done"`
	Total      int          `json:"total"`
	File       *string      `json:"file"`
	Result     *IndexResult `json:"result"`
	Error      *string      `json:"error"`
}

// IndexStart 是「开始建索引」的应答。
type IndexStart struct {
	Started bool     `json:"started"`
	Running bool     `json:"running"`
	Job     IndexJob `json:"job"`
}

// IndexProgress 是一次进度回调。
type IndexProgress struct {
	Phase string
	Done  int
	Total int
	File  string
	Error string
}

// IndexResult 是一次重建索引的结果汇总。
type IndexResult struct {
	OK          int      `json:"ok"`
	Count       int      `json:"count"`
	Encoded     int      `json:"encoded"`
	Reused      int      `json:"reused"`
	Skipped     int      `json:"skipped"`
	Removed     []string `json:"removed"`
	TextCount   int      `json:"textCount"`
	TextEncoded int      `json:"textEncoded"`
	TextReused  int      `json:"textReused"`
	TextSkipped int      `json:"textSkipped"`
	RemovedText []string `json:"removedText"`
	ElapsedMs   int64    `json:"elapsedMs"`
	BuiltAt     *string  `json:"builtAt"`
	Encoder     string   `json:"encoder"`
	TextEncoder string   `json:"textEncoder"`
}

// StartIndex 起一个后台建索引任务；已在跑就直接返回当前状态。
//
// wait=true 会一直等到任务结束（对应前端的「跑完再返回」用法）。
func (s *Service) StartIndex(wait bool) IndexStart {
	s.mu.Lock()
	if s.job.Running {
		job := s.job
		s.mu.Unlock()
		return IndexStart{Started: false, Running: true, Job: job}
	}

	startedAt := time.Now().UnixMilli()
	s.job = IndexJob{Running: true, StartedAt: &startedAt, Phase: "scan"}
	done := make(chan struct{})
	s.done = done
	job := s.job
	s.mu.Unlock()

	go func() {
		result, err := s.BuildIndex(func(progress IndexProgress) {
			s.mu.Lock()
			s.job.Phase = progress.Phase
			s.job.Done = progress.Done
			s.job.Total = progress.Total
			if progress.File != "" {
				file := progress.File
				s.job.File = &file
			} else {
				s.job.File = nil
			}
			s.mu.Unlock()
		})

		s.mu.Lock()
		if err != nil {
			message := errorText(err)
			s.job.Error = &message
			s.job.Phase = "error"
		} else {
			s.job.Result = &result
			s.job.Phase = "done"
			s.job.Done = result.Count
			s.job.Total = result.Count
		}
		finishedAt := time.Now().UnixMilli()
		s.job.FinishedAt = &finishedAt
		s.job.Running = false
		s.job.File = nil
		s.mu.Unlock()
		close(done)
	}()

	if wait {
		<-done
		s.mu.Lock()
		job = s.job
		s.mu.Unlock()
		return IndexStart{Started: true, Running: false, Job: job}
	}
	return IndexStart{Started: true, Running: true, Job: job}
}

// IndexProgress 读当前任务状态，供前端轮询。
func (s *Service) IndexProgress() IndexJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.job
}

/* ---------------------------------------------------------------- 建索引 */

// BuildIndex 全量重建索引（带增量复用），图片与描述一次跑完。
//
// 图片签名没变就复用已有向量，签名变了或新图才重新编码；
// 描述签名没变也同样复用，没有描述的图不进文本索引。
// 两份索引一起落盘，图库里已删掉的图片留下的孤儿条目会被一并清掉。
func (s *Service) BuildIndex(report func(IndexProgress)) (IndexResult, error) {
	startedAt := time.Now()
	if report == nil {
		report = func(IndexProgress) {}
	}

	files := ListLibraryFiles(s.LibraryDir)
	previous, previousInfo := LoadImageIndex(ImageIndexPath(s.DataDir))
	previousText, previousTextInfo := LoadTextIndex(TextIndexPath(s.DataDir))
	descriptions := LoadDescriptions(DescriptionPath(s.DataDir))

	previousByFile := make(map[string]IndexEntry, len(previous.Entries))
	if previousInfo.Compatible {
		for _, entry := range previous.Entries {
			previousByFile[entry.File] = entry
		}
	}
	previousTextByFile := make(map[string]TextIndexEntry, len(previousText.Entries))
	if previousTextInfo.Compatible {
		for _, entry := range previousText.Entries {
			previousTextByFile[entry.File] = entry
		}
	}

	nextEntries := make([]IndexEntry, 0, len(files))
	nextTextEntries := make([]TextIndexEntry, 0, len(files))
	encoded, reused, skipped := 0, 0, 0
	textEncoded, textReused, textSkipped := 0, 0, 0
	total := len(files) * 2
	report(IndexProgress{Phase: "scan", Done: 0, Total: total})

	for index, file := range files {
		stepBase := index * 2
		data, err := os.ReadFile(filepath.Join(s.LibraryDir, file.File))
		if err != nil {
			skipped++
			textSkipped++
			report(IndexProgress{Phase: "skip", Done: stepBase + 2, Total: total, File: file.File})
			continue
		}

		signature := FileSignature(file.File, file.Bytes, file.MtimeMs)
		cached, ok := previousByFile[file.File]
		if ok && cached.Signature == signature && cached.Vector != "" {
			nextEntries = append(nextEntries, cached)
			reused++
			report(IndexProgress{Phase: "reuse", Done: stepBase + 1, Total: total, File: file.File})
		} else if info, err := EncodeImage(data); err != nil {
			// 单张图坏掉不该让整次重建失败，记成跳过并说明原因
			skipped++
			report(IndexProgress{Phase: "skip", Done: stepBase + 1, Total: total, File: file.File, Error: errorText(err)})
		} else {
			nextEntries = append(nextEntries, IndexEntry{
				File:      file.File,
				Vector:    info.Base64,
				Signature: signature,
				Width:     info.Width,
				Height:    info.Height,
				Format:    info.Format,
				AddedAt:   nowISO(),
			})
			encoded++
			report(IndexProgress{Phase: "encode", Done: stepBase + 1, Total: total, File: file.File})
		}

		description := descriptions.Entries[file.File].Text
		entry, hasEntry := textEntryFor(file.File, description)
		cachedText, textOK := previousTextByFile[file.File]
		if !hasEntry {
			textSkipped++
			report(IndexProgress{Phase: "text-skip", Done: stepBase + 2, Total: total, File: file.File})
		} else if textOK && cachedText.Signature == TextSignature(description) && cachedText.Vector != "" {
			if cachedText.Norm == 0 {
				cachedText.Norm = entry.Norm
			}
			nextTextEntries = append(nextTextEntries, cachedText)
			textReused++
			report(IndexProgress{Phase: "text-reuse", Done: stepBase + 2, Total: total, File: file.File})
		} else {
			nextTextEntries = append(nextTextEntries, entry)
			textEncoded++
			report(IndexProgress{Phase: "text-encode", Done: stepBase + 2, Total: total, File: file.File})
		}
	}

	kept := make(map[string]bool, len(nextEntries))
	for _, entry := range nextEntries {
		kept[entry.File] = true
	}
	removed := make([]string, 0)
	for _, entry := range previous.Entries {
		if !kept[entry.File] {
			removed = append(removed, entry.File)
		}
	}

	keptText := make(map[string]bool, len(nextTextEntries))
	for _, entry := range nextTextEntries {
		keptText[entry.File] = true
	}
	removedText := make([]string, 0)
	for _, entry := range previousText.Entries {
		if !keptText[entry.File] {
			removedText = append(removedText, entry.File)
		}
	}

	var builtAt *string
	if len(nextEntries) > 0 {
		stamp := nowISO()
		builtAt = &stamp
	}
	var textBuiltAt *string
	if len(nextTextEntries) > 0 {
		stamp := nowISO()
		textBuiltAt = &stamp
	}

	imageDoc := IndexDoc{
		Schema:  IndexSchema,
		Encoder: IndexEncoder{ID: EncoderID, Dim: VectorDim, Config: EncoderConfigV1()},
		BuiltAt: builtAt,
		Count:   len(nextEntries),
		Entries: nextEntries,
	}
	textDoc := TextIndexDoc{
		Schema:  IndexSchema,
		Encoder: TextEncoderMeta{ID: TextEncoderID, Dim: TextDim, Config: TextEncoderConfigV1()},
		BuiltAt: textBuiltAt,
		Count:   len(nextTextEntries),
		Entries: nextTextEntries,
	}
	if err := WriteJSONAtomic(ImageIndexPath(s.DataDir), imageDoc); err != nil {
		return IndexResult{}, err
	}
	if err := WriteJSONAtomic(TextIndexPath(s.DataDir), textDoc); err != nil {
		return IndexResult{}, err
	}

	report(IndexProgress{Phase: "done", Done: total, Total: total})

	return IndexResult{
		OK:          1,
		Count:       len(nextEntries),
		Encoded:     encoded,
		Reused:      reused,
		Skipped:     skipped,
		Removed:     removed,
		TextCount:   len(nextTextEntries),
		TextEncoded: textEncoded,
		TextReused:  textReused,
		TextSkipped: textSkipped,
		RemovedText: removedText,
		ElapsedMs:   elapsedMs(startedAt),
		BuiltAt:     builtAt,
		Encoder:     EncoderID,
		TextEncoder: TextEncoderID,
	}, nil
}

// textEntryFor 按描述生成一条文本索引条目。
//
// 描述为空（或分词后没有有效词）时 ok=false，表示这张图不该进文本索引；
// Norm 是量化前的向量长度，检索时用它算查询覆盖率，所以必须一起落盘。
func textEntryFor(file, description string) (TextIndexEntry, bool) {
	encoded := EncodeText(description)
	if encoded.Empty {
		return TextIndexEntry{}, false
	}
	return TextIndexEntry{
		File:      file,
		Vector:    encoded.Base64,
		Norm:      encoded.Norm,
		Terms:     termsOfText(encoded.Terms),
		Signature: TextSignature(description),
		UpdatedAt: nowISO(),
	}, true
}

// termsOfText 把带权重的词摊平成索引里只存词本身的列表。
func termsOfText(terms []TextTerm) []string {
	out := make([]string, 0, len(terms))
	for _, item := range terms {
		out = append(out, item.Term)
	}
	return out
}

/* ---------------------------------------------------------------- 图库 */

// ImageItem 是图库里一张图 + 它的索引状态。
type ImageItem struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	URL           string  `json:"url"`
	Bytes         int64   `json:"bytes"`
	Mtime         string  `json:"mtime"`
	Indexed       bool    `json:"indexed"`
	Stale         bool    `json:"stale"`
	Width         *int    `json:"width"`
	Height        *int    `json:"height"`
	Format        string  `json:"format"`
	Description   string  `json:"description"`
	DescriptionAt *string `json:"descriptionAt"`
	TextIndexed   bool    `json:"textIndexed"`
	TextStale     bool    `json:"textStale"`
}

// Images 列出图库并附上每张图的索引状态。
//
// `stale` 表示索引里的向量与磁盘上的文件已经对不上（文件被改过），需要重建。
func (s *Service) Images() []ImageItem {
	files := ListLibraryFiles(s.LibraryDir)
	loaded, loadedInfo := LoadImageIndex(ImageIndexPath(s.DataDir))
	textLoaded, textInfo := LoadTextIndex(TextIndexPath(s.DataDir))
	descriptions := LoadDescriptions(DescriptionPath(s.DataDir))

	indexedByFile := make(map[string]IndexEntry, len(loaded.Entries))
	if loadedInfo.Compatible {
		for _, entry := range loaded.Entries {
			indexedByFile[entry.File] = entry
		}
	}
	textByFile := make(map[string]TextIndexEntry, len(textLoaded.Entries))
	if textInfo.Compatible {
		for _, entry := range textLoaded.Entries {
			textByFile[entry.File] = entry
		}
	}

	images := make([]ImageItem, 0, len(files))
	for _, file := range files {
		entry, indexed := indexedByFile[file.File]
		textEntry, textIndexed := textByFile[file.File]
		description := descriptions.Entries[file.File]

		item := ImageItem{
			ID:          file.File,
			Name:        file.File,
			URL:         imageURL(file.File),
			Bytes:       file.Bytes,
			Mtime:       isoFromMs(file.MtimeMs),
			Indexed:     indexed,
			Stale:       indexed && entry.Signature != FileSignature(file.File, file.Bytes, file.MtimeMs),
			Format:      strings.TrimPrefix(strings.ToLower(filepath.Ext(file.File)), "."),
			Description: description.Text,
			TextIndexed: textIndexed,
			TextStale:   textIndexed && textEntry.Signature != TextSignature(description.Text),
		}
		if indexed {
			width, height := entry.Width, entry.Height
			item.Width = &width
			item.Height = &height
			if entry.Format != "" {
				item.Format = entry.Format
			}
		}
		if description.UpdatedAt != "" {
			stamp := description.UpdatedAt
			item.DescriptionAt = &stamp
		}
		images = append(images, item)
	}
	return images
}

/* ---------------------------------------------------------------- 入库 */

// SaveRequest 是一次入库请求。
type SaveRequest struct {
	Data        []byte
	Name        string
	Description string
}

// SaveImageResult 是一次入库的结果。
type SaveImageResult struct {
	OK          int    `json:"ok"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Reused      bool   `json:"reused"`
	Bytes       int64  `json:"bytes"`
	Format      string `json:"format"`
	Description string `json:"description"`
}

// SaveLibraryImage 存一张图进图库，并把描述一起落盘。
//
// 描述不进图片文件本身（不改字节、不影响判重），单独记在 descriptions.json 里。
func (s *Service) SaveLibraryImage(data []byte, name, description string) (SaveImageResult, error) {
	if int64(len(data)) > DefaultMaxBytes {
		return SaveImageResult{}, statusErr(413, "图片超过 %dMB 上限", DefaultMaxBytes/1024/1024)
	}
	trimmedDescription := NormalizeDisplay(description)
	saved, err := SaveLibraryImage(s.LibraryDir, data, name)
	if err != nil {
		return SaveImageResult{}, err
	}

	stored, _, err := s.setDescription(saved.File, trimmedDescription)
	if err != nil {
		return SaveImageResult{}, err
	}

	return SaveImageResult{
		OK:          1,
		ID:          saved.File,
		Name:        saved.File,
		Reused:      saved.Reused,
		Bytes:       saved.Bytes,
		Format:      saved.Format,
		Description: stored,
	}, nil
}

// DescribeResult 是改描述的结果。
type DescribeResult struct {
	OK          int    `json:"ok"`
	ID          string `json:"id"`
	Description string `json:"description"`
	Changed     bool   `json:"changed"`
}

// DescribeImage 改一张图的描述；传空串即清除描述。
//
// 只动 descriptions.json，不碰索引 —— 文本索引由 BuildIndex 同步。
func (s *Service) DescribeImage(file, text string) (DescribeResult, error) {
	safe := SafeFileName(file)
	if safe == "" || !IsLibraryFileName(safe) {
		return DescribeResult{}, statusErr(400, "非法的文件名：%s", file)
	}
	if _, err := os.Stat(filepath.Join(s.LibraryDir, safe)); err != nil {
		return DescribeResult{}, statusErr(404, "图片不存在：%s", safe)
	}
	description, changed, err := s.setDescription(safe, NormalizeDisplay(text))
	if err != nil {
		return DescribeResult{}, err
	}
	return DescribeResult{OK: 1, ID: safe, Description: description, Changed: changed}, nil
}

// setDescription 写入描述并回读落盘后的文本；changed 表示这次是否真的改了内容。
//
// 描述内容没变就不落盘，避免每次重传同一张图都改写 descriptions.json。
func (s *Service) setDescription(file, text string) (string, bool, error) {
	doc := LoadDescriptions(DescriptionPath(s.DataDir))
	if existing, ok := doc.Entries[file]; ok && existing.Text == text {
		return existing.Text, false, nil
	}
	if text == "" {
		delete(doc.Entries, file)
	} else {
		doc.Entries[file] = DescriptionEntry{Text: text, UpdatedAt: nowISO()}
	}
	if err := WriteDescriptions(DescriptionPath(s.DataDir), doc); err != nil {
		return "", false, err
	}
	return text, true, nil
}

// DeleteResult 是删除一张图的结果。
type DeleteResult struct {
	OK        int    `json:"ok"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	IndexFile string `json:"indexFile"`
}

// DeleteImage 删除一张图，并把两份索引与描述里对应的条目一并摘掉。
//
// 孤儿条目如果不摘，删掉的图仍会出现在检索结果里（指向一个 404 地址）。
func (s *Service) DeleteImage(file string) (DeleteResult, error) {
	safe, err := DeleteLibraryImage(s.LibraryDir, s.DataDir, file)
	if err != nil {
		return DeleteResult{}, err
	}
	return DeleteResult{OK: 1, ID: safe, Name: safe, IndexFile: ImageIndexPath(s.DataDir)}, nil
}

/* -------------------------------------------------------------- 演示图 */

// GenerateResult 是生成一张演示图的结果。
type GenerateResult struct {
	OK     int    `json:"ok"`
	ID     string `json:"id"`
	Name   string `json:"name"`
	Seed   uint32 `json:"seed"`
	Hue    int    `json:"hue"`
	Size   int    `json:"size"`
	Reused bool   `json:"reused"`
}

// GenerateTestImage 画一张测试图并直接入库。
//
// 传同一个 seed / hue 就能复现同一张图，方便反复验证「检索是否命中」；
// 同参数的图内容一致，入库时按 SHA-1 判重会直接复用已有文件。
func (s *Service) GenerateTestImage(seed, hue, size any) (GenerateResult, error) {
	params, err := NormalizeGenerateParams(seed, hue, size)
	if err != nil {
		return GenerateResult{}, err
	}
	payload, err := DrawTestImage(params)
	if err != nil {
		return GenerateResult{}, err
	}
	name := "generated-" + hex8(params.Seed) + "-" + itoa(params.Hue) + ".png"
	saved, err := SaveLibraryImage(s.LibraryDir, payload, name)
	if err != nil {
		return GenerateResult{}, err
	}
	return GenerateResult{
		OK:     1,
		ID:     saved.File,
		Name:   saved.File,
		Seed:   params.Seed,
		Hue:    params.Hue,
		Size:   params.Size,
		Reused: saved.Reused,
	}, nil
}

/* ---------------------------------------------------------------- 检索 */

// ImageHit 是以图搜图的一条命中。
type ImageHit struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Score       float64 `json:"score"`
	Width       *int    `json:"width"`
	Height      *int    `json:"height"`
	Weak        bool    `json:"weak"`
	URL         string  `json:"url"`
	Description string  `json:"description"`
}

// SearchResult 是以图搜图的结果。
type SearchResult struct {
	IndexEmpty bool       `json:"indexEmpty"`
	Items      []ImageHit `json:"items"`
	Threshold  *float64   `json:"threshold"`
	Candidates int        `json:"candidates"`
	ElapsedMs  int64      `json:"elapsedMs"`
	Reason     *string    `json:"reason"`
}

// RelativeThreshold 是相对阈值：最低分 minScore，加上「均值 + 0.6 × (最高分 − 均值)」的抬升。
//
// 单个候选没有可比较的分布，直接使用 minScore，避免阈值等于唯一分数。
func RelativeThreshold(scores []float64, minScore float64) float64 {
	if len(scores) < 2 {
		return minScore
	}
	var sum, max float64
	max = math.Inf(-1)
	for _, score := range scores {
		sum += score
		if score > max {
			max = score
		}
	}
	mean := sum / float64(len(scores))
	return math.Max(minScore, mean+0.6*(max-mean))
}

// Search 按图检索。
//
// 检索结果的阈值是相对的：绝对下限之外还要求分数接近本次分布的高位，
// 否则图库里每张图都会以 0.5x 的分数「命中」。
func (s *Service) Search(data []byte, limit *int, minScore *float64) (SearchResult, error) {
	startedAt := time.Now()
	takeLimit := clampInt(SearchDefaults.Limit, 1, MaxSearchLimit)
	if limit != nil {
		takeLimit = clampInt(*limit, 1, MaxSearchLimit)
	}
	thresholdBase := SearchDefaults.MinScore
	if minScore != nil {
		thresholdBase = *minScore
	}

	loaded, loadedInfo := LoadImageIndex(ImageIndexPath(s.DataDir))
	if !loadedInfo.Compatible || len(loaded.Entries) == 0 {
		reason := loadedInfo.Reason
		if loadedInfo.Compatible {
			reason = "索引里还没有任何图片"
		}
		return SearchResult{
			IndexEmpty: true,
			Items:      []ImageHit{},
			Candidates: 0,
			ElapsedMs:  elapsedMs(startedAt),
			Reason:     &reason,
		}, nil
	}

	query, err := EncodeImage(data)
	if err != nil {
		return SearchResult{}, statusErr(400, "查询图无法解码：%s", errorText(err))
	}

	// 一次拿到清单，既能判断图片是否还在，又能在命中时按需取图
	present := make(map[string]bool, len(loaded.Entries))
	for _, file := range ListLibraryFiles(s.LibraryDir) {
		present[file.File] = true
	}

	type scoredItem struct {
		file   string
		score  float64
		width  *int
		height *int
	}
	scored := make([]scoredItem, 0, len(loaded.Entries))
	for _, entry := range loaded.Entries {
		if !present[entry.File] {
			continue
		}
		vector := DequantizeVector(entry.Vector)
		if len(vector) == 0 {
			continue
		}
		width, height := entry.Width, entry.Height
		scored = append(scored, scoredItem{
			file:   entry.File,
			score:  Cosine(query.Vector, vector),
			width:  &width,
			height: &height,
		})
	}

	if len(scored) == 0 {
		reason := "索引里的图片都已不存在"
		return SearchResult{
			IndexEmpty: true,
			Items:      []ImageHit{},
			Candidates: 0,
			ElapsedMs:  elapsedMs(startedAt),
			Reason:     &reason,
		}, nil
	}

	sort.SliceStable(scored, func(i, j int) bool { return scored[i].score > scored[j].score })
	scores := make([]float64, len(scored))
	for index, item := range scored {
		scores[index] = item.score
	}
	threshold := RelativeThreshold(scores, thresholdBase)

	hits := make([]scoredItem, 0, len(scored))
	for _, item := range scored {
		if item.score > threshold {
			hits = append(hits, item)
		}
	}
	weak := false
	if len(hits) == 0 {
		// 一个都没过线时给出前 3 名，但明确标成「弱相关」，避免前端空白无从判断
		limit := 3
		if len(scored) < limit {
			limit = len(scored)
		}
		hits = scored[:limit]
		weak = true
	}
	if len(hits) > takeLimit {
		hits = hits[:takeLimit]
	}

	descriptions := LoadDescriptions(DescriptionPath(s.DataDir))
	picked := make([]ImageHit, 0, len(hits))
	for _, item := range hits {
		picked = append(picked, ImageHit{
			ID:          item.file,
			Name:        item.file,
			Score:       round4(item.score),
			Width:       item.width,
			Height:      item.height,
			Weak:        weak,
			URL:         imageURL(item.file),
			Description: descriptions.Entries[item.file].Text,
		})
	}

	thresholdValue := round4(threshold)
	return SearchResult{
		IndexEmpty: false,
		Items:      picked,
		Threshold:  &thresholdValue,
		Candidates: len(scored),
		ElapsedMs:  elapsedMs(startedAt),
	}, nil
}

// TextHit 是文搜图的一条命中。
type TextHit struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Highlight   []string `json:"highlight"`
	Score       float64  `json:"score"`
	Cos         float64  `json:"cos"`
	Coverage    float64  `json:"coverage"`
	Width       *int     `json:"width"`
	Height      *int     `json:"height"`
	Weak        bool     `json:"weak"`
	URL         string   `json:"url"`
}

// TextSearchResult 是文搜图的结果。
type TextSearchResult struct {
	IndexEmpty    bool      `json:"indexEmpty"`
	Items         []TextHit `json:"items"`
	Threshold     *float64  `json:"threshold"`
	Candidates    int       `json:"candidates"`
	EmptyReason   string    `json:"emptyReason,omitempty"`
	SkippedNoText int       `json:"skippedNoText"`
	Query         string    `json:"query,omitempty"`
	Terms         int       `json:"terms,omitempty"`
	ElapsedMs     int64     `json:"elapsedMs"`
	Reason        *string   `json:"reason"`
}

// SearchText 按文字检索：查询文字编码成向量，与每张图的描述向量比对。
//
// 只和描述比，不和图片向量比 —— 两个编码器不共享向量空间。
// 打分是「余弦 + 查询覆盖率」的综合分，因此描述里出现查询词（哪怕是长句中的一部分）
// 就能拿到较高分，长描述也不会把短查询稀释掉。
func (s *Service) SearchText(text string, limit *int, minScore *float64) (TextSearchResult, error) {
	startedAt := time.Now()
	query := EncodeText(text)
	if query.Empty {
		return TextSearchResult{}, statusErr(400, "查询文字里没有可用于匹配的词")
	}

	takeLimit := clampInt(TextSearchDefaults.Limit, 1, MaxSearchLimit)
	if limit != nil {
		takeLimit = clampInt(*limit, 1, MaxSearchLimit)
	}
	thresholdBase := TextSearchDefaults.MinScore
	if minScore != nil {
		thresholdBase = *minScore
	}

	loaded, loadedInfo := LoadTextIndex(TextIndexPath(s.DataDir))
	descriptions := LoadDescriptions(DescriptionPath(s.DataDir))
	files := ListLibraryFiles(s.LibraryDir)
	skippedNoText := 0
	for _, file := range files {
		if descriptions.Entries[file.File].Text == "" {
			skippedNoText++
		}
	}

	if !loadedInfo.Compatible || len(loaded.Entries) == 0 {
		reason := loadedInfo.Reason
		if loadedInfo.Compatible {
			if skippedNoText < len(files) {
				reason = "描述已保存，请先生成索引"
			} else {
				reason = "还没有任何图片填写了描述"
			}
		}
		return TextSearchResult{
			IndexEmpty:    true,
			Items:         []TextHit{},
			Candidates:    0,
			EmptyReason:   "text-index",
			SkippedNoText: skippedNoText,
			ElapsedMs:     elapsedMs(startedAt),
			Reason:        &reason,
		}, nil
	}

	type scoredItem struct {
		file        string
		description string
		cos         float64
		coverage    float64
		score       float64
	}
	scored := make([]scoredItem, 0, len(loaded.Entries))
	for _, entry := range loaded.Entries {
		description := descriptions.Entries[entry.File].Text
		if entry.Signature != TextSignature(description) {
			continue
		}
		vector := DequantizeVector(entry.Vector)
		if len(vector) == 0 {
			continue
		}
		cos := Cosine(query.Vector, vector)
		docNorm := entry.Norm
		if docNorm == 0 {
			docNorm = NormOfVector(vector)
		}
		coverage, score := ScoreTextPair(cos, query.Norm, docNorm)
		scored = append(scored, scoredItem{
			file:        entry.File,
			description: description,
			cos:         cos,
			coverage:    coverage,
			score:       score,
		})
	}

	if len(scored) == 0 {
		reason := "没有可用的文本索引，请重新生成索引"
		return TextSearchResult{
			IndexEmpty:    true,
			Items:         []TextHit{},
			Candidates:    0,
			EmptyReason:   "text-index",
			SkippedNoText: skippedNoText,
			ElapsedMs:     elapsedMs(startedAt),
			Reason:        &reason,
		}, nil
	}

	sort.SliceStable(scored, func(i, j int) bool { return scored[i].score > scored[j].score })
	scores := make([]float64, len(scored))
	for index, item := range scored {
		scores[index] = item.score
	}
	threshold := RelativeThreshold(scores, thresholdBase)

	hits := make([]scoredItem, 0, len(scored))
	for _, item := range scored {
		if item.score > threshold {
			hits = append(hits, item)
		}
	}
	weak := false
	if len(hits) == 0 {
		limit := 3
		if len(scored) < limit {
			limit = len(scored)
		}
		hits = scored[:limit]
		weak = true
	}
	if len(hits) > takeLimit {
		hits = hits[:takeLimit]
	}

	picked := make([]TextHit, 0, len(hits))
	for _, item := range hits {
		picked = append(picked, TextHit{
			ID:          item.file,
			Name:        item.file,
			Description: item.description,
			Highlight:   append([]string{}, MatchedTerms(query.Terms, item.description)...),
			Score:       round4(item.score),
			Cos:         round4(item.cos),
			Coverage:    round4(item.coverage),
			Weak:        weak,
			URL:         imageURL(item.file),
		})
	}

	thresholdValue := round4(threshold)
	return TextSearchResult{
		IndexEmpty:    false,
		Items:         picked,
		Threshold:     &thresholdValue,
		Candidates:    len(scored),
		SkippedNoText: skippedNoText,
		Query:         query.Normalized,
		Terms:         query.Unique,
		ElapsedMs:     elapsedMs(startedAt),
	}, nil
}

/* ---------------------------------------------------------------- 状态 */

// LibraryStatus 是图库的汇总计数。
type LibraryStatus struct {
	Count       int    `json:"count"`
	Indexed     int    `json:"indexed"`
	Pending     int    `json:"pending"`
	Stale       int    `json:"stale"`
	Described   int    `json:"described"`
	Undescribed int    `json:"undescribed"`
	Dir         string `json:"dir"`
}

// IndexStatus 是图片索引的汇总。
type IndexStatus struct {
	Exists     bool    `json:"exists"`
	Compatible bool    `json:"compatible"`
	Reason     *string `json:"reason"`
	Count      int     `json:"count"`
	BuiltAt    *string `json:"builtAt"`
	Encoder    string  `json:"encoder"`
	Dim        int     `json:"dim"`
	File       string  `json:"file"`
}

// TextIndexStatus 是文本索引的汇总。
type TextIndexStatus struct {
	Exists     bool    `json:"exists"`
	Compatible bool    `json:"compatible"`
	Reason     *string `json:"reason"`
	Count      int     `json:"count"`
	BuiltAt    *string `json:"builtAt"`
	Pending    int     `json:"pending"`
	Stale      int     `json:"stale"`
	Encoder    string  `json:"encoder"`
	Dim        int     `json:"dim"`
	MaxChars   int     `json:"maxChars"`
	File       string  `json:"file"`
}

// EncoderMeta 是编码器指纹（含配置快照）。
type EncoderMeta struct {
	ID     string `json:"id"`
	Dim    int    `json:"dim"`
	Config any    `json:"config"`
}

// SearchParams 是检索默认参数。
type SearchParams struct {
	Limit    int     `json:"limit"`
	MinScore float64 `json:"minScore"`
}

// StatusResult 是首页要的全部状态。
type StatusResult struct {
	Library     LibraryStatus   `json:"library"`
	Index       IndexStatus     `json:"index"`
	Text        TextIndexStatus `json:"text"`
	Orphan      []string        `json:"orphan"`
	OrphanText  []string        `json:"orphanText"`
	Encoder     EncoderMeta     `json:"encoder"`
	TextEncoder EncoderMeta     `json:"textEncoder"`
	Search      SearchParams    `json:"search"`
	TextSearch  SearchParams    `json:"textSearch"`
	Job         IndexJob        `json:"job"`
}

// Status 汇总图库 / 索引 / 文本索引 / 待建 / 过期 / 孤儿条目。
func (s *Service) Status() StatusResult {
	files := ListLibraryFiles(s.LibraryDir)
	loaded, loadedInfo := LoadImageIndex(ImageIndexPath(s.DataDir))
	textLoaded, textInfo := LoadTextIndex(TextIndexPath(s.DataDir))
	descriptions := LoadDescriptions(DescriptionPath(s.DataDir))

	entryByFile := make(map[string]IndexEntry, len(loaded.Entries))
	if loadedInfo.Compatible {
		for _, entry := range loaded.Entries {
			entryByFile[entry.File] = entry
		}
	}
	textEntryByFile := make(map[string]TextIndexEntry, len(textLoaded.Entries))
	if textInfo.Compatible {
		for _, entry := range textLoaded.Entries {
			textEntryByFile[entry.File] = entry
		}
	}

	libraryFiles := make(map[string]bool, len(files))
	state := make([]ImageItem, 0, len(files))
	for _, file := range files {
		libraryFiles[file.File] = true
		entry, indexed := entryByFile[file.File]
		textEntry, textIndexed := textEntryByFile[file.File]
		state = append(state, ImageItem{
			ID:          file.File,
			Name:        file.File,
			Indexed:     indexed,
			Stale:       indexed && entry.Signature != FileSignature(file.File, file.Bytes, file.MtimeMs),
			Description: descriptions.Entries[file.File].Text,
			TextIndexed: textIndexed,
			TextStale:   textIndexed && textEntry.Signature != TextSignature(descriptions.Entries[file.File].Text),
		})
	}

	orphan := make([]string, 0)
	for _, entry := range loaded.Entries {
		if !libraryFiles[entry.File] {
			orphan = append(orphan, entry.File)
		}
	}
	orphanText := make([]string, 0)
	for _, entry := range textLoaded.Entries {
		if !libraryFiles[entry.File] {
			orphanText = append(orphanText, entry.File)
		}
	}

	library := LibraryStatus{
		Count: len(state),
		Dir:   s.LibraryDir,
	}
	textPending, textStale := 0, 0
	for _, item := range state {
		switch {
		case item.Indexed && !item.Stale:
			library.Indexed++
		case !item.Indexed:
			library.Pending++
		case item.Stale:
			library.Stale++
		}
		if item.Description != "" {
			library.Described++
			if !item.TextIndexed {
				textPending++
			}
			if item.TextStale {
				textStale++
			}
		}
	}
	library.Undescribed = library.Count - library.Described

	result := StatusResult{
		Library: library,
		Index: IndexStatus{
			Exists:     loadedInfo.Exists,
			Compatible: loadedInfo.Compatible,
			Reason:     nilIfEmpty(loadedInfo.Reason),
			Encoder:    EncoderID,
			Dim:        VectorDim,
			File:       ImageIndexPath(s.DataDir),
		},
		Text: TextIndexStatus{
			Exists:     textInfo.Exists,
			Compatible: textInfo.Compatible,
			Reason:     nilIfEmpty(textInfo.Reason),
			Pending:    textPending,
			Stale:      textStale,
			Encoder:    TextEncoderID,
			Dim:        TextDim,
			MaxChars:   TextMaxChars,
			File:       TextIndexPath(s.DataDir),
		},
		Orphan:      orphan,
		OrphanText:  orphanText,
		Encoder:     EncoderMeta{ID: EncoderID, Dim: VectorDim, Config: EncoderConfigV1()},
		TextEncoder: EncoderMeta{ID: TextEncoderID, Dim: TextDim, Config: TextEncoderConfigV1()},
		Search:      SearchParams{Limit: SearchDefaults.Limit, MinScore: SearchDefaults.MinScore},
		TextSearch:  SearchParams{Limit: TextSearchDefaults.Limit, MinScore: TextSearchDefaults.MinScore},
		Job:         s.IndexProgress(),
	}
	if loadedInfo.Compatible {
		result.Index.Count = loaded.Count
		result.Index.BuiltAt = loaded.BuiltAt
	}
	if textInfo.Compatible {
		result.Text.Count = textLoaded.Count
		result.Text.BuiltAt = textLoaded.BuiltAt
	}
	return result
}

/* ---------------------------------------------------------------- 工具 */

// imageURL 返回某张图的可访问地址；文件名必须转义，否则中文名 / 空格会让路径失效。
func imageURL(file string) string {
	return "/images/" + url.PathEscape(file)
}

// round4 对齐前端 `Number(value.toFixed(4))`：结果里只保留 4 位小数。
func round4(value float64) float64 {
	return math.Round(value*10000) / 10000
}

// nilIfEmpty 把空串转成 nil，让 JSON 里出现 null 而不是 ""。
func nilIfEmpty(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// nowISO 返回带毫秒的 UTC 时间戳，格式与 JavaScript 的 toISOString 一致。
func nowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// isoFromMs 把毫秒时间戳转成 ISO 字符串。
func isoFromMs(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// elapsedMs 返回从 startedAt 到现在的毫秒数。
func elapsedMs(startedAt time.Time) int64 {
	return time.Since(startedAt).Milliseconds()
}
