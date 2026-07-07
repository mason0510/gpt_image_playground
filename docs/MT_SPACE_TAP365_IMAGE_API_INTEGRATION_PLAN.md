# MT: space.tap365.org 接入 Mason Grok 图片生成与图片编辑 API 计划

更新时间：2026-07-07  
范围：只给后续实现者的接入计划；本文件不代表已改代码、已发布或已做生产验收。

## 1. 一句话结论

`gpt_image_playground` 已经具备 OpenAI-compatible Images API 调用框架，接入 Mason Grok 图片能力不需要推倒重做；最小改造是新增/预置 Grok 配置，并处理“生成模型”和“编辑模型”不同的问题：

| 能力 | Endpoint | 请求类型 | 模型 |
|---|---|---|---|
| 图片生成 | `POST /v1/images/generations` | JSON | `grok-imagine-1.0` |
| 图片编辑 | `POST /v1/images/edits` | `multipart/form-data` | `grok-imagine-1.0-edit` |

当前项目的 endpoint path 已经匹配：`images/generations`、`images/edits`。主要缺口不是路由，而是产品配置、模型分流、尺寸白名单、URL 参考图转文件、错误码展示和真实业务验收。

## 2. 当前项目现状

项目路径：

```text
/Users/houzi/code/06-production-business-money-live/gpt_image_playground
```

技术栈：

```text
React + Vite + TypeScript
```

关键脚本：

```bash
npm run dev
npm run build
npm run test
npm run deploy:cf
```

当前线上站点：

```text
https://space.tap365.org
```

本次调研只写计划文档，未改业务代码、未发布、未调用生产接口。

## 3. 当前已有接口与调用链

关键文件：

| 文件 | 作用 |
|---|---|
| `src/lib/api.ts` | 图片 API 总入口，按 provider 分发 |
| `src/lib/openaiCompatibleImageApi.ts` | OpenAI-compatible Images API 实际调用实现 |
| `src/lib/apiProfiles.ts` | provider/profile 默认配置、自定义服务商配置 |
| `src/types.ts` | `ApiProfile`、`TaskParams`、自定义服务商类型 |
| `src/components/SettingsModal.tsx` | API 配置 UI、导入/导出 provider 配置 |
| `server/limited-free-proxy/main.go` | `space.tap365.org/api-proxy` 后端代理与 limited-free 额度逻辑 |
| `docs/API.md` | 当前 API 文档 |

当前 OpenAI-compatible 调用逻辑：

```text
src/lib/api.ts
  -> getActiveApiProfile(settings)
  -> provider= fal ? callFalAiImageApi : callOpenAICompatibleImageApi
  -> src/lib/openaiCompatibleImageApi.ts
```

当前内置 provider：

```ts
export type BuiltInApiProvider = 'openai' | 'sublb' | 'fal'
```

其中 `openai` / `sublb` 都走 OpenAI-compatible Images API。

## 4. 当前已有 endpoint path

`src/lib/openaiCompatibleImageApi.ts` 内置 path：

```ts
generationPath: 'images/generations'
editPath: 'images/edits'
```

`src/lib/apiProfiles.ts` 自定义服务商默认 path：

```ts
DEFAULT_CUSTOM_PROVIDER_PATHS = {
  generationPath: 'images/generations',
  editPath: 'images/edits',
  taskPath: 'images/tasks/{task_id}',
}
```

也就是说，只要 `baseUrl` 是：

```text
https://sub-lb.tap365.org/v1
```

最终请求会落到：

```text
https://sub-lb.tap365.org/v1/images/generations
https://sub-lb.tap365.org/v1/images/edits
```

如果走同源代理，前端会请求：

```text
https://space.tap365.org/api-proxy/v1/images/generations
https://space.tap365.org/api-proxy/v1/images/edits
```

再由代理转发到上游。

## 5. Mason Grok API 清单

### 5.1 图片生成

```http
POST <BASE_URL>/v1/images/generations
Authorization: Bearer <API_KEY>
Content-Type: application/json
```

请求体：

```json
{
  "model": "grok-imagine-1.0",
  "prompt": "一只小橘猫坐在蓝色机器人旁边，简洁科技插画风格",
  "n": 1,
  "size": "1024x1024"
}
```

### 5.2 图片编辑

```http
POST <BASE_URL>/v1/images/edits
Authorization: Bearer <API_KEY>
Content-Type: multipart/form-data
```

表单字段：

```text
model=grok-imagine-1.0-edit
prompt=<编辑指令>
image=@source.png 或 image[]=@source.png
mask=@mask.png 可选
size=1024x1024 可选
n=1 可选
```

重要边界：

- `image` / `image[]` 必须是真实 multipart 文件字段。
- 不能把远程 URL 字符串直接当 `image` 字段传给 `/v1/images/edits`。
- 如果要支持 URL 参考图，必须先把 URL 下载成 `Blob/File`，再 append 到 `FormData`；或让后端代理下载 URL 后重建 multipart。

### 5.3 Grok 尺寸白名单

```text
1024x1024
1024x1792
1280x720
1792x1024
720x1280
```

接入时建议在 UI 层给 Grok profile 限制尺寸选项，避免用户选择当前 Grok 上游不支持的 `auto`、`2K`、`4K` 或 OpenAI 专属尺寸。

## 6. 推荐接入方式

### 方案 A：最小接入，复用内置 `sublb` provider

适合先快速让 `space.tap365.org` 能调通 Grok 生图/编辑。

建议 profile：

```json
{
  "name": "Mason Grok Image",
  "provider": "sublb",
  "baseUrl": "https://sub-lb.tap365.org/v1",
  "model": "grok-imagine-1.0",
  "apiMode": "images",
  "apiProxy": true,
  "streamImages": false
}
```

优点：

- path 已匹配，不需要新增请求层。
- 生成 JSON、编辑 multipart 当前项目都已经有。
- 可以先通过设置页手动配置验证。

缺点：

- 当前 `ApiProfile` 只有一个 `model` 字段；编辑时也会传 `profile.model`。
- 生成应传 `grok-imagine-1.0`，编辑应传 `grok-imagine-1.0-edit`，需要补模型分流。

### 方案 B：新增 Grok preset / provider draft

适合正式产品化。

建议新增一个显式 preset：

```text
provider: sublb 或 grok-sublb
name: Mason Grok Image
baseUrl: https://sub-lb.tap365.org/v1
imageGenerationModel: grok-imagine-1.0
imageEditModel: grok-imagine-1.0-edit
sizes: 1024x1024, 1024x1792, 1280x720, 1792x1024, 720x1280
```

如果不想扩展 provider 类型，可仍使用 `provider='sublb'`，只在 profile 上增加可选字段 `editModel`。

## 7. 图片生成接入计划

### 7.1 当前代码能复用的部分

`src/lib/openaiCompatibleImageApi.ts` 生成请求当前已构造 JSON：

```ts
{
  model: profile.model,
  prompt,
  size: params.size,
  output_format: params.output_format,
  moderation: params.moderation,
  quality: params.quality,
  n: params.n
}
```

Grok 最小需要：

```json
{
  "model": "grok-imagine-1.0",
  "prompt": "...",
  "size": "1024x1024",
  "n": 1
}
```

建议：

1. 对 Grok profile，默认 `model=grok-imagine-1.0`。
2. 禁用或过滤 Grok 不支持的参数，至少不要强依赖 `quality`、`output_format`、`moderation` 被上游接受。
3. UI 默认 `size=1024x1024`，`n=1`。
4. 若上游对多图 `n` 有限制，limited-free 场景先限制 `n<=2`；自带 key 场景按上游实际限制处理。

### 7.2 生成验收

真实验收不能只看 `/v1/models` 或首页打开。必须用目标 key 调：

```bash
curl --noproxy '*' -X POST 'https://sub-lb.tap365.org/v1/images/generations' \
  -H 'Authorization: Bearer <API_KEY>' \
  -H 'Content-Type: application/json' \
  --data-binary '{
    "model": "grok-imagine-1.0",
    "prompt": "一只小橘猫坐在蓝色机器人旁边，简洁科技插画风格",
    "n": 1,
    "size": "1024x1024"
  }'
```

通过标准：

- HTTP 200。
- 返回 `data[0].b64_json` 或可下载 `data[0].url`。
- 前端能展示图片，任务记录里能保存输出。

## 8. 图片编辑接入计划

### 8.1 当前代码能复用的部分

当前编辑判断：

```ts
const isEdit = inputImageDataUrls.length > 0
```

当前编辑请求会构造 `FormData`：

```ts
formData.append('model', profile.model)
formData.append('prompt', prompt)
formData.append('size', params.size)
formData.append('image[]', blob, `input-${i + 1}.${ext}`)
formData.append('mask', maskBlob, 'mask.png') // 可选
```

这已经符合 `/v1/images/edits` 的基本形态，但模型需要切成：

```text
grok-imagine-1.0-edit
```

### 8.2 必改点：生成模型和编辑模型分离

推荐最小类型改造：

```ts
interface ApiProfile {
  model: string
  editModel?: string
}
```

请求侧改为：

```ts
const requestModel = isEdit ? (profile.editModel || profile.model) : profile.model
```

然后：

```ts
formData.append('model', requestModel)
```

Grok preset 写入：

```text
model=grok-imagine-1.0
editModel=grok-imagine-1.0-edit
```

兼容性：

- 对现有 OpenAI / SubLB / 自定义 provider，未配置 `editModel` 时继续使用 `model`，不破坏旧配置。
- 导入/导出配置要带上 `editModel`。
- 设置页需要显示“编辑模型 ID（可选）”，或只对 Grok preset 内置不展示。

### 8.3 `image` vs `image[]`

当前项目默认上传 `image[]`。Mason API 口径接受：

```text
image=@source.png 或 image[]=@source.png
```

建议保留当前 `image[]`，因为它天然支持多参考图；如后续发现某上游只认 `image`，再在 custom provider file mapping 中把字段切成 `image`。

### 8.4 编辑验收

必须用真实本地图片 multipart 测：

```bash
curl --noproxy '*' -X POST 'https://sub-lb.tap365.org/v1/images/edits' \
  -H 'Authorization: Bearer <API_KEY>' \
  -F 'model=grok-imagine-1.0-edit' \
  -F 'prompt=去掉画面里的扇子，替换成一把菜刀' \
  -F 'size=1024x1024' \
  -F 'n=1' \
  -F 'image=@source.png;type=image/png'
```

通过标准：

- HTTP 200。
- 返回 `data[0].b64_json` 或可下载 `data[0].url`。
- 前端从已有参考图进入编辑模式，能拿到编辑结果。
- 如果带 mask，也要单独测 `mask=@mask.png`。

## 9. URL 参考图支持方案

用户明确希望 `/v1/images/edits` 支持 URL 参考图。这里要分两层：

### 9.1 前端层支持 URL 输入

当前 `InputImage` 是 data URL：

```ts
interface InputImage {
  id: string
  dataUrl: string
}
```

所以前端支持 URL 参考图的最小方案是：

1. 用户输入图片 URL。
2. 前端 `fetch(url)` 下载图片。
3. 校验 `Content-Type` 是 `image/png`、`image/jpeg`、`image/webp` 等。
4. 转成 `Blob` / data URL，进入现有 `inputImageDataUrls` 流程。
5. 编辑请求仍按 multipart 文件上传，不把 URL 字符串传给上游。

风险：

- 浏览器 CORS 可能拦截第三方图片下载。
- 防盗链、302、过大图片会失败。
- 用户 URL 可能泄露来源，需在 UI 提示。

### 9.2 后端代理层支持 URL 下载

如果要绕过 CORS，建议在 `server/limited-free-proxy` 或专门后端增加“远程图片下载并转文件”的能力。

推荐非标准字段：

```text
image_url=<https://...>
image_url[]=<https://...>
mask_url=<https://...>
```

代理收到后：

1. 校验 URL 只允许 `http/https`。
2. 禁止 userinfo。
3. 禁止 localhost、内网、metadata IP。
4. 限制跳转次数。
5. 限制最大字节数，建议单图不超过 50MB。
6. 校验响应 `Content-Type` 或 magic bytes 是图片。
7. 下载成字节后重建 multipart：把 `image_url` 转成真正的 `image` / `image[]` 文件 part。
8. 再转发到 `/v1/images/edits`。

注意：这是后端能力，不是当前前端直接把 URL 塞到 `image` 字段就能实现。

## 10. 前端改造点

| 改造点 | 文件 | 建议 |
|---|---|---|
| Grok preset | `src/lib/apiProfiles.ts` / 设置页 | 新增 Mason Grok Image 默认配置 |
| 编辑模型字段 | `src/types.ts`、`apiProfiles.ts`、`SettingsModal.tsx` | 给 `ApiProfile` 增加 `editModel?: string` |
| 请求模型分流 | `src/lib/openaiCompatibleImageApi.ts` | `isEdit ? editModel || model : model` |
| 尺寸白名单 | 参数 UI 相关组件 | Grok profile 只展示 Grok 支持尺寸 |
| URL 参考图 | 输入图片组件 / 图片导入逻辑 | URL 下载成 Blob/data URL 后复用现有编辑链路 |
| 错误展示 | 任务错误展示组件 | 优先显示上游 `error.code` 和 `error.message` |
| 配置导入/导出 | `SettingsModal.tsx` | profile 导出时包含 `editModel` 与 Grok preset |

## 11. 后端 / limited-free proxy 改造点

`server/limited-free-proxy/main.go` 当前默认上游：

```text
UPSTREAM_BASE_URL=https://sub-lb.tap365.org
```

limited-free 当前允许：

```text
GET /v1/models
GET /v1/limited-free/quota
POST path 包含 /images/
```

因此：

```text
/v1/images/generations
/v1/images/edits
```

理论上都在 limited-free 允许范围内。

需要核对/修正：

1. `maxImagesPerRequest` 代码是 `2`，但 `docs/API.md` 写过“单次最多 4 张图”，需要统一。
2. 如果 Grok 编辑成本高，limited-free 是否允许 edits 要单独确认；如果允许，要把计费口径写清楚。
3. 对 `/v1/images/edits` 的 multipart 请求，额度计算要正确识别 `n`，没有 `n` 时按 1。
4. 代理日志只能记录安全摘要，不能记录图片二进制、完整 key、完整 token。
5. 如果新增 `image_url` 下载能力，必须做 SSRF 防护和大小限制。

## 12. 配置项与密钥管理

生产配置原则：

- 真实 API Key 只放服务端环境变量或用户自己输入的本地浏览器配置，不写入仓库。
- 不在文档、日志、前端 bundle 中展开真实 key。
- 如果走 `space.tap365.org/api-proxy` 的 limited-free 模式，前端只能使用 sentinel/free 模式标记，由代理替换为服务端 key。
- 如果用户填写自己的 key，前端按当前项目逻辑直接 Bearer 或通过 proxy 转发，注意不要在 debug trace 中泄漏完整 key。

建议配置：

```text
baseUrl=https://sub-lb.tap365.org/v1
model=grok-imagine-1.0
editModel=grok-imagine-1.0-edit
timeout=240~600s
apiProxy=true（线上 space.tap365.org 推荐）
```

## 13. 错误码与错误处理

前端应优先透传 OpenAI-compatible 错误结构：

```json
{
  "error": {
    "message": "...",
    "type": "invalid_request_error",
    "code": "..."
  }
}
```

展示建议：

| code | 前端建议 |
|---|---|
| `missing_prompt` | 提示用户填写 prompt |
| `missing_image` | 提示编辑模式必须上传/选择参考图 |
| `unsupported_model` | 提示当前模型不支持该能力，检查生成/编辑模型配置 |
| `unsupported_image_type` | 提示仅支持 png/jpg/jpeg/webp |
| `image_too_large` | 提示单图超过上游限制，压缩后重试 |
| `too_many_images` | 提示参考图数量过多 |
| `stream_not_supported` | 自动关闭 stream 或提示该接口不支持流式 |
| `upstream_error` | 展示上游错误摘要，并记录 request id/trace |
| `free_request_image_limit` | limited-free 单次图片数量超限 |
| `free_request_4k_not_allowed` | limited-free 不允许 4K |
| `limited_free_endpoint_not_allowed` | limited-free 不允许该 endpoint |

注意：用户要的是 `code`，不是只写自然语言错误原因。后续接口文档和 UI 错误展示都应保留 `error.code`。

## 14. 验收计划

### 14.1 本地构建验收

```bash
cd /Users/houzi/code/06-production-business-money-live/gpt_image_playground
npm run test
npm run build
```

### 14.2 真实业务验收

不能用 `/health`、首页 200、`/v1/models` 200 替代。

必须验收：

| 项目 | 验收内容 | 通过标准 |
|---|---|---|
| 生图 | `/v1/images/generations` + `grok-imagine-1.0` | 返回真实图片并可展示 |
| 编辑 | `/v1/images/edits` + `grok-imagine-1.0-edit` + 本地文件 | 返回真实编辑图片并可展示 |
| mask 编辑 | `/v1/images/edits` + `mask` | mask 生效或至少上游接受并返回图片 |
| URL 参考图 | URL -> Blob/File -> edits | 不把 URL 当文本字段；能成功编辑 |
| limited-free | sentinel key 走 `/api-proxy` | 额度扣减正确，错误码正确 |
| 自带 key | 用户 key 走直连或 proxy | 不受 limited-free 限制，错误码透传 |

### 14.3 Postman / CLI 验收

项目已有：

```text
docs/space.tap365.org.postman_collection.json
```

后续实现后建议补两个 request：

```text
Grok Image Generation: POST /v1/images/generations, model=grok-imagine-1.0
Grok Image Edit: POST /v1/images/edits, model=grok-imagine-1.0-edit, multipart image file
```

如果用 Postman CLI / Newman：

```bash
newman run docs/space.tap365.org.postman_collection.json
```

没有可用环境变量时，不要把失败 key 写进 collection；用本地环境文件或 CI secret 注入。

## 15. 推荐实施顺序

```text
1. 新增 editModel 类型和配置兼容
2. 请求层按 isEdit 分流 model/editModel
3. 新增 Mason Grok preset：生成 grok-imagine-1.0，编辑 grok-imagine-1.0-edit
4. UI 限制 Grok 尺寸白名单
5. 补 URL 参考图：前端下载 Blob 优先；CORS 不足再做后端 image_url
6. 修正文档中 limited-free 单次 2/4 张不一致
7. 补 Postman/Newman 或 smoke case
8. 本地 test/build
9. 预发/线上真实 generations + edits readback
```

## 16. 风险与不做项

本计划不做：

- 不接视频生成。
- 不改生产配置。
- 不发布 `space.tap365.org`。
- 不读取 `.env` 或展开任何真实 API Key。
- 不保证 `grok-imagine-1.0` 本身可用于编辑；编辑应使用 `grok-imagine-1.0-edit`。
- 不把历史接口跑通过当成当前线上可用事实，发布前必须重新真实验收。

主要风险：

| 风险 | 处理 |
|---|---|
| 单 `model` 字段导致编辑误传 `grok-imagine-1.0` | 增加 `editModel` |
| URL 参考图被 CORS 拦截 | 后端代理下载并重建 multipart |
| Grok 不支持 OpenAI 参数 | 对 Grok profile 过滤/忽略非必要参数 |
| limited-free 文档和代码额度不一致 | 以代码或产品口径统一后再发布 |
| 上游返回 URL，浏览器二次下载失败 | 保留 raw URL，并通过同源 proxy 下载 |
| 错误只展示 message，不展示 code | UI 与文档都保留 `error.code` |

## 17. 给后续实现者的最小代码提示

最小核心改动示意：

```ts
// types.ts
export interface ApiProfile {
  model: string
  editModel?: string
  // ...existing fields
}
```

```ts
// openaiCompatibleImageApi.ts
const isEdit = inputImageDataUrls.length > 0
const requestModel = isEdit ? (profile.editModel || profile.model) : profile.model

// generation body
body.model = requestModel

// edit form
formData.append('model', requestModel)
```

Grok preset 示例：

```json
{
  "name": "Mason Grok Image",
  "provider": "sublb",
  "baseUrl": "https://sub-lb.tap365.org/v1",
  "model": "grok-imagine-1.0",
  "editModel": "grok-imagine-1.0-edit",
  "apiMode": "images",
  "apiProxy": true,
  "streamImages": false
}
```

如果短期不想改类型，也可以先用自定义 provider 临时接入，但仍绕不过“生成/编辑模型不同”的问题；正式接入建议补 `editModel`。
