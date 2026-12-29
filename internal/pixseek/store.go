package pixseek

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/dgraph-io/badger/v4"
)

/* ------------------------------------------------------------------ 命名 */

// FileSignature 是增量重建索引的唯一判据：编码器指纹 + 文件名哈希 + 字节数 + 写入时间。
//
// 比纯时间戳稳（复制文件不会改变内容），也比纯内容哈希便宜（不必读字节）。
func FileSignature(fileName string, size int64, mtimeMs int64) string {
	return EncoderID + "#" + hex8(fnv1a(fileName)) + "#" + strconv.FormatInt(size, 10) + "#" + strconv.FormatInt(mtimeMs, 10)
}

// SafeFileName 取 basename 并把路径分隔符与可疑字符换成下划线。
// 返回空串表示名字不可用。
func SafeFileName(input string) string {
	base := StripPath(input)
	var builder strings.Builder
	for _, char := range base {
		switch char {
		case '\\', '/', ':', '*', '?', '"', '<', '>', '|':
			builder.WriteRune('_')
		default:
			builder.WriteRune(char)
		}
	}
	out := strings.TrimSpace(builder.String())
	return truncate(out, 160)
}

// isLibraryExt 判断扩展名是否在图片白名单内。
func isLibraryExt(name string) bool {
	return LibraryExtensions[strings.ToLower(filepath.Ext(name))]
}

// IsLibraryFileName 判断文件名是否是可入库的图片名。
func IsLibraryFileName(name string) bool {
	safe := SafeFileName(name)
	return safe != "" && safe == name && isLibraryExt(safe)
}

// imageStem 去掉图片后缀只留主干，用于同名冲突时的候选名。
func imageStem(input string) string {
	base := SafeFileName(input)
	if base == "" {
		return "image"
	}
	lower := strings.ToLower(base)
	dot := strings.LastIndex(lower, ".")
	if dot <= 0 {
		return truncate(base, 120)
	}
	if !LibraryExtensions[lower[dot:]] {
		return truncate(base, 120)
	}
	stem := strings.TrimSpace(base[:dot])
	if stem == "" {
		return "image"
	}
	return truncate(stem, 120)
}

// truncate 按 rune 截断，避免把多字节字符切碎。
func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit])
}

/* ------------------------------------------------------------------ 哈希 */

// sha1Hex 返回内容的 SHA-1 十六进制串，作为图库判重的键。
func sha1Hex(data []byte) string {
	digest := sha1.Sum(data)
	return hex.EncodeToString(digest[:])
}

/* ------------------------------------------------------------------ 列表 */

// LibraryFile 是一张图的元信息。
type LibraryFile struct {
	File    string
	Bytes   int64
	MtimeMs int64
}

// libraryInfo 是 bi/<file> 里存的内容：不读图片字节就能列库、算签名、判重。
type libraryInfo struct {
	File    string `json:"file"`
	Bytes   int64  `json:"bytes"`
	MtimeMs int64  `json:"mtimeMs"`
	Hash    string `json:"hash"`
	Format  string `json:"format"`
}

// ListLibraryFiles 列出图库里的图片，按文件名排序保证结果稳定。
//
// 只遍历元信息前缀，不会把图片字节读出来。
func ListLibraryFiles(db *DB) []LibraryFile {
	files := make([]LibraryFile, 0)
	err := db.store.View(func(txn *badger.Txn) error {
		return forEachValue(txn, keyInfoPrefix, func(_ string, value []byte) error {
			var info libraryInfo
			if err := json.Unmarshal(value, &info); err != nil {
				// 单条元信息坏了不该让整个图库变空
				return nil
			}
			if info.File == "" {
				return nil
			}
			files = append(files, LibraryFile{File: info.File, Bytes: info.Bytes, MtimeMs: info.MtimeMs})
			return nil
		})
	})
	if err != nil {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].File < files[j].File })
	return files
}

// readLibraryInfo 读一张图的元信息。
func readLibraryInfo(txn *badger.Txn, file string) (libraryInfo, bool, error) {
	var info libraryInfo
	found, err := getJSON(txn, blobInfoKey(file), &info)
	return info, found, err
}

// existingImage 查一个文件名是否已被占用，以及它的内容哈希。
//
// 读失败按「不存在」处理，让上层拿到 404 而不是 500；
// 真正的库故障会在随后的写入里暴露出来。
func existingImage(db *DB, file string) (libraryInfo, bool) {
	var info libraryInfo
	found := false
	_ = db.store.View(func(txn *badger.Txn) error {
		var err error
		info, found, err = readLibraryInfo(txn, file)
		return err
	})
	return info, found
}

// ReadImageBytes 读一张图的原始字节和写入时间；不存在时 found=false。
func ReadImageBytes(db *DB, file string) (data []byte, mtimeMs int64, found bool) {
	_ = db.store.View(func(txn *badger.Txn) error {
		info, ok, err := readLibraryInfo(txn, file)
		if err != nil || !ok {
			return nil
		}
		item, err := txn.Get(blobKey(file))
		if err != nil {
			return nil
		}
		value, err := item.ValueCopy(nil)
		if err != nil {
			return nil
		}
		data, mtimeMs, found = value, info.MtimeMs, true
		return nil
	})
	return data, mtimeMs, found
}

/* ------------------------------------------------------------------ 写入 */

// SaveResult 是一次入库的结果。
type SaveResult struct {
	File   string
	Reused bool
	Bytes  int64
	Hash   string
	Format string
}

// SaveLibraryImage 把图片存进图库。
//
//   - 扩展名由真实解码格式决定，不信任客户端给的文件名；
//   - 内容相同（SHA-1 一致）直接复用已有记录，避免同一张图被存两遍；
//   - 同名但内容不同就追加 hash 前缀后缀。
//
// 判重靠 h/<sha1> 这一条内容哈希索引：它指向库里已存的那份文件，
// 因此「同内容不同名」只留一份字节，而上游以哈希为主键的做法也是这个语义。
func SaveLibraryImage(db *DB, data []byte, originalName string) (SaveResult, error) {
	info, err := EncodeImage(data)
	if err != nil {
		return SaveResult{}, err
	}
	ext, ok := FormatToExt[info.Format]
	if !ok {
		return SaveResult{}, statusErr(415, "不支持的图片格式：%s", info.Format)
	}

	hash := sha1Hex(data)
	base := imageStem(originalName)
	mtimeMs := nowMillis()

	if existing, found := imageByHash(db, hash); found {
		return SaveResult{
			File:   existing.File,
			Reused: true,
			Bytes:  existing.Bytes,
			Hash:   hash,
			Format: existing.Format,
		}, nil
	}

	for attempt := 0; attempt < 8; attempt++ {
		name := base
		if attempt > 0 {
			name = base + "-" + hash[:8]
			if attempt > 1 {
				name += "-" + strconv.Itoa(attempt)
			}
		}
		fileName := name + ext

		existing, found := existingImage(db, fileName)
		if !found {
			record, err := json.Marshal(libraryInfo{
				File:    fileName,
				Bytes:   int64(len(data)),
				MtimeMs: mtimeMs,
				Hash:    hash,
				Format:  info.Format,
			})
			if err != nil {
				return SaveResult{}, err
			}
			// 图片字节、元信息与哈希索引一起提交，不会出现「有元信息没图片」的记录
			if err := db.commit([]kv{
				{key: blobKey(fileName), value: data},
				{key: blobInfoKey(fileName), value: record},
				{key: hashKey(hash), value: []byte(fileName)},
			}); err != nil {
				return SaveResult{}, err
			}
			return SaveResult{File: fileName, Bytes: int64(len(data)), Hash: hash, Format: info.Format}, nil
		}
		if existing.Hash == hash {
			return SaveResult{File: fileName, Reused: true, Bytes: existing.Bytes, Hash: hash, Format: existing.Format}, nil
		}
	}

	return SaveResult{}, statusErr(409, "文件名冲突过多，请换一个名字再试")
}

// imageByHash 按内容哈希找库里已有的那份文件。
//
// 哈希索引只是一条文件名指针，元信息才是真身：指针指向的记录已被删掉时按未命中处理，
// 顺手把失效的指针清掉，免得它一直留在库里挡着同名内容重新入库。
func imageByHash(db *DB, hash string) (libraryInfo, bool) {
	var info libraryInfo
	found := false
	_ = db.store.Update(func(txn *badger.Txn) error {
		item, err := txn.Get(hashKey(hash))
		if errors.Is(err, badger.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		value, err := item.ValueCopy(nil)
		if err != nil {
			return err
		}
		file := string(value)
		info, found, err = readLibraryInfo(txn, file)
		if err != nil {
			return err
		}
		if !found || info.Hash != hash {
			_ = txn.Delete(hashKey(hash))
			found = false
		}
		return nil
	})
	return info, found
}

// DeleteLibraryImage 删除一张图，并同步摘掉两份索引与描述里的记录。
func DeleteLibraryImage(db *DB, fileName string) (string, error) {
	safe := SafeFileName(fileName)
	if safe == "" || !isLibraryExt(safe) {
		return "", statusErr(400, "非法的文件名：%s", fileName)
	}
	info, found := existingImage(db, safe)
	if !found {
		return "", statusErr(404, "图片不存在：%s", safe)
	}

	// 一个事务把图片、元信息、哈希索引、索引条目、文本条目、描述全删掉：
	// 中途失败不会留下「图没了但索引还在」的孤儿状态
	err := db.store.Update(func(txn *badger.Txn) error {
		for _, key := range [][]byte{
			blobKey(safe),
			blobInfoKey(safe),
			hashKey(info.Hash),
			imageEntryKey(safe),
			textEntryKey(safe),
			descEntryKey(safe),
		} {
			if err := txn.Delete(key); err != nil {
				return err
			}
		}
		return refreshCounts(txn)
	})
	if err != nil {
		return "", err
	}
	return safe, nil
}

/* -------------------------------------------------------------- 索引元信息 */

// refreshCounts 在一个事务里重新统计两份索引的条目数，并回写元信息。
//
// 条目是逐条增删的，而 count 是读侧唯一的「有多少条」来源，
// 不同步的话界面上的数字会越删越离谱。
func refreshCounts(txn *badger.Txn) error {
	imageCount, err := countPrefix(txn, keyImagePrefix)
	if err != nil {
		return err
	}
	textCount, err := countPrefix(txn, keyTextPrefix)
	if err != nil {
		return err
	}
	if err := writeCount(txn, keyImageMeta, imageCount); err != nil {
		return err
	}
	return writeCount(txn, keyTextMeta, textCount)
}

// countPrefix 统计某个前缀下的记录条数。
func countPrefix(txn *badger.Txn, prefix string) (int, error) {
	options := badger.DefaultIteratorOptions
	options.Prefix = []byte(prefix)
	options.PrefetchValues = false

	count := 0
	iterator := txn.NewIterator(options)
	defer iterator.Close()
	for iterator.Seek([]byte(prefix)); iterator.ValidForPrefix([]byte(prefix)); iterator.Next() {
		count++
	}
	return count, nil
}

// writeCount 把条目数写回对应的索引元信息；元信息还不存在就什么都不做。
//
// 按字段打补丁而不是反序列化再序列化：图片索引与文本索引的元信息结构不同，
// 用同一个结构体过一遍会把 encoder 冲掉。count 归零时连 builtAt 一起清掉，
// 一份空索引不该显示「生成于某时」。
func writeCount(txn *badger.Txn, key string, count int) error {
	item, err := txn.Get([]byte(key))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	value, err := item.ValueCopy(nil)
	if err != nil {
		return err
	}

	var meta map[string]any
	if err := json.Unmarshal(value, &meta); err != nil {
		return err
	}
	meta["count"] = count
	if count == 0 {
		meta["builtAt"] = nil
	}

	payload, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return txn.Set([]byte(key), payload)
}
