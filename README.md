# LocalPixSeek-go

本地以图搜图 / 以文搜图服务，Go 单文件可执行版。

由 [LocalPixSeek-static_web](https://github.com/qzddmyc/LocalPixSeek-static_web) 改写而来：
向量计算从浏览器搬到服务端，存储从 IndexedDB 换成一个 Badger 库，前端页面用 `go:embed` 编进二进制。

## 启动

需要 Go 1.24+。

```bash
go run ./cmd/server
```

然后打开 <http://127.0.0.1:8617>。

打包成单个可执行文件：

```bash
go build -o localpixseek.exe ./cmd/server
./localpixseek.exe
```

首次运行会在工作目录下自动创建 `data/badger/`，图片字节、两份索引和描述全部存在这个 Badger 库里。

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LOCALPIXSEEK_HOST` | `127.0.0.1` | 监听地址 |
| `LOCALPIXSEEK_PORT` | `8617` | 监听端口 |
| `LOCALPIXSEEK_DATA` | `./data/badger` | Badger 存储目录（图片 + 索引 + 描述） |

同一个存储目录同一时刻只能被一个进程打开，第二个实例会直接报错退出。

## 目录

```
.
├── .github/workflows/
├── cmd/server/main.go        HTTP 路由、请求解析、静态资源托管
├── internal/pixseek/
│   ├── encoder.go            图片 → 80 维 Lab 直方图向量 → int8 base64
│   ├── textencoder.go        描述文本 → 128 维特征哈希向量 → int8 base64
│   ├── generate.go           演示图生成（mulberry32 伪随机 → PNG）
│   ├── db.go                 Badger 库：键布局、打开 / 关闭、value log 回收、分批提交
│   ├── index.go              索引记录结构、加载校验、整份索引的回写
│   ├── store.go              文件签名、文件名消毒、入库 / 删除同步摘索引
│   ├── service.go            业务层：图库 / 双索引 / 图搜图 / 文搜图 / 生成图
│   └── config.go             常量、编码器配置、错误类型
└── web/                      前端资源（index.html / styles.css / app.js / api.js）
```

存储布局（都是同一个 Badger 库里的键前缀）：

```
m/state        库级元信息（首次打开时写入）
m/image-index  图片索引元信息（编码器指纹、生成时间、条目数）
m/text-index   文本索引元信息
b/<文件名>      图片原始字节
bi/<文件名>     图片轻量元信息（字节数、写入时间、SHA-1、真实格式）
h/<sha1>       内容哈希 → 文件名，用于「同内容不同名只存一份」
iv/<文件名>     一条图片视觉索引
tv/<文件名>     一条描述文本索引
d/<文件名>      一条描述原文
```

图库以**文件名**为主键，另用 `h/<sha1>` 做内容判重：只要库里已有这份内容，换什么名字上传都会复用已有文件（返回 `reused: true`），同内容只占一份字节；同名但内容不同则追加 hash 后缀。
列库、判重只看 `bi/*` 与 `h/*`，不必把几十 MB 的图片整个读出来；图片字节走 value log，删除后由后台 GC 定期回收。

备份或迁移整个图库，就是拷贝 `data/badger/` 这一个目录。

### 磁盘占用

Badger 打开时会按选项值预先占位 value log 与 memtable 文件，实测 Windows 上是**真实占用磁盘**（不是稀疏文件），所以这里把默认值调小了：

| 选项 | 默认 | 本版本 | 打开时占位 |
| --- | --- | --- | --- |
| `ValueLogFileSize` | 1GB | 64MB | 约 128MB |
| `MemTableSize` | 64MB | 32MB | 约 64MB |
| `BlockCacheSize` | 256MB | 32MB | 内存 |

空库打开约 192MB，关闭时按实际写入量收缩；删掉图片后旧的 value log 由每 5 分钟一次的 GC 回收，磁盘占用随之下降。

## HTTP API

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `GET` | `/api/status` | 图库 / 索引 / 编码器状态 |
| `GET` | `/api/images` | 图片列表（含描述与尺寸） |
| `POST` | `/api/images` | 上传入库，multipart：`file` + `description` |
| `DELETE` | `/api/images/{name}` | 删除图片，并同步摘掉两份索引与描述 |
| `GET` | `/images/{name}` | 图片字节（`cache-control: public, max-age=60`） |
| `POST` | `/api/index` | 生成索引；`?wait=1` 阻塞返回 200，否则后台跑并返回 202 |
| `GET` | `/api/index/progress` | 索引进度 |
| `POST` | `/api/search` | 图搜图，支持 multipart / JSON（`image` 或 `dataUrl`）/ 裸 body |
| `POST` | `/api/search-text` | 文搜图，JSON：`{text, limit, minScore}` |
| `POST` | `/api/describe` | 保存描述，JSON：`{id, text}` |
| `POST` | `/api/generate` | 生成演示图，JSON：`{seed, hue, size}` |

限制：图片 ≤ 30 MiB（上传 / 检索时为 multipart 开销放宽 2 MiB），JSON 请求体 ≤ 1 MiB，`limit` ≤ 40。

`/api/status` 的 `library.dir` 是相对工作目录的写法（如 `data/badger`），库目录在工作目录之外时才回退成绝对路径。

除静态页面外，响应均为 JSON，错误统一为 `{"error": "..."}`，`cache-control: no-store`。

## 核心逻辑

### 图搜图：80 维视觉向量

1. 解码图片（`jpeg` / `png` / `gif` / `webp` / `tiff`），先按 `DecodeConfig` 拦解压炸弹（≤ 64 M 像素）；
2. 等比缩到 256px、铺白底、双线性重采样；
3. 逐像素转 Lab，累加三通道直方图与统计量，输出 80 维：
   - 0–63：64 槽直方图的 Hellinger 归一化 `sqrt(h_i/n)`；
   - 64–79：权重总和、A/B 占比、方差、L/A/B 均值、三通道标准差、暗部 / 亮部 / 饱和占比、实心度与纵横比常量；
4. 量化成 int8（`round(v*127)`）后 base64 存进索引；检索时反量化再 L2 归一化，算余弦相似度。

阈值是**相对**的：单候选直接用绝对下限，否则 `max(minScore, mean + 0.6*(max - mean))`。全部落选时返回前 3 名并标 `weak: true`，避免页面空白无从判断。

### 文搜图：128 维特征哈希向量

保存描述不会立刻建文本索引，点「一键生成索引」时才一起建；文搜图始终只比文本向量，不与图片向量混算。

- 中文取单字（权重 0.6）与相邻双字（权重 1），英文 / 数字取整词（权重 1）及 `len >= 4` 时的 3-gram（权重 0.45）；
- 每个词项用 FNV-1a（按 UTF-16 code unit 迭代）哈希到 128 维中的某一槽，带符号累加，权重为 `scale*(1+log(count))`；
- 检索时 `score = 0.5*cos + 0.5*coverage`，`coverage` 衡量查询被描述覆盖的比例，抵消短查询被长描述稀释。

匹配基于**文字特征**而非语义：支持部分词语重合，不理解同义词。

### 演示图生成

`POST /api/generate` 用 mulberry32 伪随机按 `seed` 画一张渐变海报，同 seed 出同图；内容 SHA-1 相同则复用已有文件并返回 `reused: true`。

## 与纯前端版的差异

| | static_web | 本版本 |
| --- | --- | --- |
| 存储 | IndexedDB | BadgerDB 单库（`data/badger/`） |
| 主键 | 内容 SHA-1 | 文件名（同名按 SHA-1 判重） |
| 判重 | 内容哈希 | 内容哈希（`h/<sha1>` 索引） |
| 向量计算 | 浏览器 Canvas | 服务端 `image` 包 |
| 重采样 | Canvas 默认 | 双线性 |
| EXIF 归正 | 有 | 无 |
| 支持格式 | 浏览器能解码的都行 | `jpeg` / `png` / `gif` / `webp` / `tiff`，**不支持 AVIF** |
| 文搜图 | 支持 | 支持（编码与打分逻辑一致） |

选中或拖入的文件会先在浏览器压到 ≤1280px 的 JPEG（`shrinkImage`），所以 AVIF 也能走这条路；
直接从剪贴板粘贴真正的 AVIF 时，后端会返回 `400 无法识别的图片`。

前端仍是同一套 `app.js` 界面，只是把 `core.js` 换成 [`web/api.js`](web/api.js)，所有调用改成 HTTP 请求。

## 开发

```bash
go vet ./...
go test ./...
```

## 发布

推送 `v` 开头的附注 tag 即触发 [`.github/workflows/release.yml`](.github/workflows/release.yml)：
先跑格式检查、`go vet`、单元测试，再交叉编译 linux / darwin / windows × amd64 / arm64 六个单文件二进制，
附上 `checksums.txt` 发布到 GitHub Release。

```bash
git tag -a v0.1.0 -m "首个版本" -m "- 一句话说明这次改了什么"
git push origin v0.1.0
```

tag 的附注正文会原样作为 Release 说明，所以版本变化写在附注里就够了；没写附注的轻量 tag 则回退成 GitHub 自动生成的说明。
