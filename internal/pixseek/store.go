package pixseek

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

/* ------------------------------------------------------------------ 命名 */

// FileSignature 是增量重建索引的唯一判据：编码器指纹 + 文件名哈希 + 字节数 + 修改时间。
//
// 比纯 mtime 稳（复制文件不会改变内容），也比纯内容哈希便宜（不必读字节）。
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

// LibraryFile 是图库里一个图片文件的元信息。
type LibraryFile struct {
	File    string
	Bytes   int64
	MtimeMs int64
}

// ListLibraryFiles 列出图库里的图片文件，按文件名排序保证结果稳定。
func ListLibraryFiles(libraryDir string) []LibraryFile {
	entries, err := os.ReadDir(libraryDir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isLibraryExt(name) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	files := make([]LibraryFile, 0, len(names))
	for _, name := range names {
		info, err := os.Stat(filepath.Join(libraryDir, name))
		if err != nil || info.IsDir() {
			continue
		}
		files = append(files, LibraryFile{
			File:    name,
			Bytes:   info.Size(),
			MtimeMs: info.ModTime().UnixMilli(),
		})
	}
	return files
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
//   - 内容相同（SHA-1 一致）直接复用已有文件，避免同一张图被索引两遍；
//   - 同名但内容不同就追加 hash 前缀后缀。
func SaveLibraryImage(libraryDir string, data []byte, originalName string) (SaveResult, error) {
	info, err := EncodeImage(data)
	if err != nil {
		return SaveResult{}, err
	}
	ext, ok := FormatToExt[info.Format]
	if !ok {
		return SaveResult{}, statusErr(415, "不支持的图片格式：%s", info.Format)
	}

	if err := os.MkdirAll(libraryDir, 0o755); err != nil {
		return SaveResult{}, err
	}

	hash := sha1Hex(data)
	base := imageStem(originalName)

	for attempt := 0; attempt < 8; attempt++ {
		name := base
		if attempt > 0 {
			name = base + "-" + hash[:8]
			if attempt > 1 {
				name += "-" + strconv.Itoa(attempt)
			}
		}
		fileName := name + ext
		filePath := filepath.Join(libraryDir, fileName)

		stat, err := os.Stat(filePath)
		if errors.Is(err, os.ErrNotExist) {
			if err := writeFileAtomic(filePath, data); err != nil {
				return SaveResult{}, err
			}
			return SaveResult{File: fileName, Bytes: int64(len(data)), Hash: hash, Format: info.Format}, nil
		}
		if err != nil {
			return SaveResult{}, err
		}
		if stat.IsDir() {
			continue
		}
		existing, err := os.ReadFile(filePath)
		if err != nil {
			return SaveResult{}, err
		}
		if sha1Hex(existing) == hash {
			return SaveResult{File: fileName, Reused: true, Bytes: int64(len(data)), Hash: hash, Format: info.Format}, nil
		}
	}

	return SaveResult{}, statusErr(409, "文件名冲突过多，请换一个名字再试")
}

// writeFileAtomic 先写临时文件再改名，避免中途失败留下半张图。
func writeFileAtomic(path string, data []byte) error {
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		os.Remove(temp)
		return err
	}
	return nil
}

// DeleteLibraryImage 删除图库里的图片，并同步摘掉两份索引里的条目。
//
// 孤儿条目如果不摘，删掉的图仍会出现在检索结果里（指向一个 404 地址）。
func DeleteLibraryImage(libraryDir, dataDir, fileName string) (string, error) {
	safe := SafeFileName(fileName)
	if safe == "" || !isLibraryExt(safe) {
		return "", statusErr(400, "非法的文件名：%s", fileName)
	}
	filePath := filepath.Join(libraryDir, safe)
	if _, err := os.Stat(filePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", statusErr(404, "图片不存在：%s", safe)
		}
		return "", err
	}
	if err := os.Remove(filePath); err != nil {
		return "", err
	}

	imageDoc, imageInfo := LoadImageIndex(ImageIndexPath(dataDir))
	if imageInfo.Compatible {
		kept := make([]IndexEntry, 0, len(imageDoc.Entries))
		for _, entry := range imageDoc.Entries {
			if entry.File != safe {
				kept = append(kept, entry)
			}
		}
		if len(kept) != len(imageDoc.Entries) {
			imageDoc.Entries = kept
			imageDoc.Count = len(kept)
			if err := WriteJSONAtomic(ImageIndexPath(dataDir), imageDoc); err != nil {
				return safe, err
			}
		}
	}

	textDoc, textInfo := LoadTextIndex(TextIndexPath(dataDir))
	if textInfo.Compatible {
		kept := make([]TextIndexEntry, 0, len(textDoc.Entries))
		for _, entry := range textDoc.Entries {
			if entry.File != safe {
				kept = append(kept, entry)
			}
		}
		if len(kept) != len(textDoc.Entries) {
			textDoc.Entries = kept
			textDoc.Count = len(kept)
			if err := WriteJSONAtomic(TextIndexPath(dataDir), textDoc); err != nil {
				return safe, err
			}
		}
	}

	descriptions := LoadDescriptions(DescriptionPath(dataDir))
	if _, ok := descriptions.Entries[safe]; ok {
		delete(descriptions.Entries, safe)
		if err := WriteDescriptions(DescriptionPath(dataDir), descriptions); err != nil {
			return safe, err
		}
	}

	return safe, nil
}
