package tools

// Package dedup 提供 HTTP 请求指纹提取功能，用于被动流量扫描器的请求去重。
//
// 去重思路：
//   - 只关注请求的"参数结构"（参数名/字段名），忽略参数的具体值。
//   - 相同接口、相同参数名但不同参数值的请求，会产生相同的指纹哈希，从而被识别为重复请求。
//   - 最终指纹由：请求方法 + URL路径 + URL Query参数名 + Body参数名 组合后取 SHA256 得到。
//
// 支持的 Body 解析格式：
//   - application/x-www-form-urlencoded  （普通表单）
//   - multipart/form-data                （文件上传）
//   - application/json                   （JSON，支持任意深度嵌套）
//   - application/xml / text/xml / SOAP  （XML，支持嵌套节点及属性）
//   - application/graphql                （GraphQL，提取 variables 字段名）
//   - application/x-yaml / text/yaml     （YAML，支持嵌套路径）
//   - text/plain 或无 Content-Type        （自动探测：JSON → XML → Form → 原始哈希）
//   - 其他未知类型                         （对 Body 原始字节取哈希作为唯一标识）
//
// 注意：无论 Body 是何种格式，URL 上的 Query 参数始终会被提取并合并进指纹。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"sort"
	"strings"
)

// CalcRequestPackHash 提取 HTTP 请求的结构指纹，返回 64 位十六进制 SHA256 字符串的前16个字符。
//
// 参数说明：
//   - method  : HTTP 请求方法，如 "GET"、"POST"，大小写不敏感
//   - rawURL  : 完整请求 URL，例如 "https://example.com/api?id=1&name=alice"
//     URL 中的 Query 参数名（如 id、name）无论什么请求方式都会被提取
//   - headers : 请求头 map，Key 大小写不敏感，主要用于读取 Content-Type
//   - body    : 请求体原始字节，GET 请求可传 nil
//
// 返回值：
//   - 相同方法 + 相同路径 + 相同参数名结构（不论参数值）的请求，返回相同哈希
//   - 参数名不同、路径不同或方法不同的请求，返回不同哈希
func CalcRequestPackHash(method, rawURL string, headers map[string]string, body []byte) string {
	// 统一转为大写，避免 get/GET/Get 被识别为不同请求
	method = strings.ToUpper(strings.TrimSpace(method))

	// ── 第一步：提取 URL 中的 Query 参数名 ──────────────────────────────────────
	// 无论是 GET/POST/PUT/DELETE，URL 后面都可能携带 ?a=1&b=2 这样的参数。
	// 例如：POST /api/user?source=web  Body 里是 JSON，此时 source 也需要被提取。
	queryKeys := extractURLQueryKeys(rawURL)

	// ── 第二步：解析 URL，提取不带参数的纯路径 ──────────────────────────────────
	// 指纹只关心路径本身，不关心 Query 参数的值，所以把 ?... 部分去掉。
	// 例如 "https://example.com/api?id=1" → basePath = "https://example.com/api"
	basePath := rawURL
	if parsed, err := url.Parse(rawURL); err == nil {
		basePath = parsed.Scheme + "://" + parsed.Host + parsed.Path
	}

	// ── 第三步：根据 Content-Type 解析 Body，提取 Body 里的参数名 ───────────────
	// 如果没有 Body（如 GET 请求），bodyKeys 为空，不影响最终指纹计算。
	contentType := getHeader(headers, "Content-Type")
	bodyKeys := extractBodyKeys(contentType, body)

	// ── 第四步：合并 URL Query 参数名 + Body 参数名，排序去重 ─────────────────────
	// 排序是为了保证：参数顺序不同但名称相同的请求，指纹也相同。
	// 例如 "?a=1&b=2" 和 "?b=2&a=1" 应视为同一结构。
	allKeys := mergeAndSort(queryKeys, bodyKeys)

	// ── 第五步：拼接指纹原文，取 SHA256 ─────────────────────────────────────────
	// 格式：METHOD|basePath|key1,key2,key3,...
	// 例如：POST|https://example.com/api|form:password,form:username,query:source
	fingerprint := fmt.Sprintf("%s|%s|%s", method, basePath, strings.Join(allKeys, ","))
	sum := sha256.Sum256([]byte(fingerprint))
	hashStr := hex.EncodeToString(sum[:])
	shortHash := ""
	if len(hashStr) < 16 {
		shortHash = hashStr // or handle error, but this never happens
	} else {
		shortHash = hashStr[:16]
	}
	return shortHash
}

// ────────────────────────────────────────────────────────────────────────────────
// URL Query 参数提取
// ────────────────────────────────────────────────────────────────────────────────

// extractURLQueryKeys 提取 URL 中 Query String 的所有参数名（忽略参数值）。
//
// 示例：
//   - "https://example.com/api?id=1&name=alice" → ["query:id", "query:name"]
//   - "https://example.com/api"                 → []
//
// 所有 Key 加 "query:" 前缀，与 Body 参数名做区分，避免同名冲突。
func extractURLQueryKeys(rawURL string) []string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	var keys []string
	for k := range parsed.Query() {
		keys = append(keys, "query:"+k)
	}
	return keys
}

// ────────────────────────────────────────────────────────────────────────────────
// Body 参数提取（按 Content-Type 分发）
// ────────────────────────────────────────────────────────────────────────────────

// extractBodyKeys 根据 Content-Type 选择对应的解析策略，提取 Body 中所有参数名。
//
// 支持的格式及对应函数：
//   - application/x-www-form-urlencoded → extractFormKeys
//   - multipart/form-data               → extractMultipartKeys
//   - application/json                  → extractJSONKeys
//   - application/xml / text/xml / SOAP → extractXMLKeys
//   - application/graphql               → extractGraphQLKeys
//   - application/x-yaml / text/yaml    → extractYAMLKeys
//   - text/plain 或空 Content-Type       → extractByAutoDetect（自动探测）
//   - 其他未知类型                        → 对 Body 原始字节取哈希
func extractBodyKeys(contentType string, body []byte) []string {
	// Body 为空时直接返回，无需解析
	if len(body) == 0 {
		return nil
	}

	// 用标准库解析 Content-Type，同时取出附加参数（如 multipart 的 boundary）
	// mime.ParseMediaType 会自动处理 charset 等附加参数，返回纯 mediaType
	ct := strings.ToLower(contentType)
	mediaType, params, _ := mime.ParseMediaType(ct)

	switch {
	// ── 普通表单 ──────────────────────────────────────────────────────────────
	case strings.Contains(mediaType, "application/x-www-form-urlencoded"):
		return extractFormKeys(body)

		// ── 文件上传（multipart）─────────────────────────────────────────────────
		// boundary 从 Content-Type 的参数中读取，例如：
		// Content-Type: multipart/form-data; boundary=----WebKit...
	case strings.Contains(mediaType, "multipart/form-data"):
		return extractMultipartKeys(body, params["boundary"])

		// ── JSON ─────────────────────────────────────────────────────────────────
	case strings.Contains(mediaType, "application/json"),
		strings.Contains(mediaType, "text/json"):
		return extractJSONKeys(body)

		// ── XML / SOAP ────────────────────────────────────────────────────────────
	case strings.Contains(mediaType, "application/xml"),
		strings.Contains(mediaType, "text/xml"),
		strings.Contains(mediaType, "application/soap+xml"):
		return extractXMLKeys(body)

		// ── GraphQL ───────────────────────────────────────────────────────────────
	case strings.Contains(mediaType, "application/graphql"):
		return extractGraphQLKeys(body)

		// ── YAML ──────────────────────────────────────────────────────────────────
	case strings.Contains(mediaType, "application/x-yaml"),
		strings.Contains(mediaType, "text/yaml"):
		return extractYAMLKeys(body)

		// ── 纯文本或无 Content-Type：自动探测格式 ─────────────────────────────────
	case strings.Contains(mediaType, "text/plain"), mediaType == "":
		return extractByAutoDetect(body)

		// ── 未知类型（二进制、私有格式等）────────────────────────────────────────
		// 无法提取参数名，直接对原始 Body 取哈希作为唯一标识。
		// 这样相同内容的未知类型请求仍能去重，不同内容则视为不同请求。
	default:
		h := sha256.Sum256(body)
		return []string{fmt.Sprintf("raw:%x", h)}
	}
}

// ────────────────────────────────────────────────────────────────────────────────
// 各格式具体解析函数
// ────────────────────────────────────────────────────────────────────────────────

// extractFormKeys 解析 application/x-www-form-urlencoded 格式的 Body。
//
// 例如 Body = "username=alice&password=123" → ["form:password", "form:username"]
// 使用 "form:" 前缀与 URL query 参数及其他格式区分。
func extractFormKeys(body []byte) []string {
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil
	}
	var keys []string
	for k := range values {
		keys = append(keys, "form:"+k)
	}
	return keys
}

// extractMultipartKeys 解析 multipart/form-data 格式的 Body（通常用于文件上传）。
//
// 解析逻辑：
//   - 普通字段（name 有值，无 filename）→ 前缀 "multipart:"
//   - 文件字段（有 filename）           → 前缀 "file:"，标明这是一个文件上传参数
//
// boundary 优先从 Content-Type 中获取，如果为空则从 Body 首行自动探测。
// 例如 Body 中有 name="file" filename="a.txt" 和 name="desc" →
// ["file:file", "multipart:desc"]
func extractMultipartKeys(body []byte, boundary string) []string {
	// Content-Type 中没有 boundary 时，尝试从 Body 首行探测
	// multipart 的首行固定格式为 "--<boundary>"
	if boundary == "" {
		boundary = detectMultipartBoundary(body)
	}
	if boundary == "" {
		// 实在找不到 boundary，降级为对 Body 取哈希
		h := sha256.Sum256(body)
		return []string{fmt.Sprintf("raw:%x", h)}
	}

	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var keys []string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			// 解析出错时停止，已收集的 key 仍然有效
			break
		}

		name := part.FormName()     // 字段名，对应 name="..."
		filename := part.FileName() // 文件名，对应 filename="..."，普通字段为空

		if filename != "" {
			// 文件上传字段，记录为 file: 前缀
			keys = append(keys, "file:"+name)
		} else if name != "" {
			// 普通表单字段
			keys = append(keys, "multipart:"+name)
		}

		// 必须将 part 内容读完或丢弃，否则 reader.NextPart() 会返回错误
		io.Copy(io.Discard, part)
		part.Close()
	}
	return keys
}

// detectMultipartBoundary 从 multipart Body 的首行探测 boundary 值。
//
// multipart 协议规定：Body 第一行为 "--<boundary>"。
// 例如首行为 "----WebKitFormBoundary7MA4YWxkTrZu0gW" → boundary = "--WebKitFormBoundary7MA4YWxkTrZu0gW"
// 去掉前两个 "--" 字符后即为 boundary 字符串。
func detectMultipartBoundary(body []byte) string {
	// 取首行（以 \n 或 \r\n 分割）
	lines := bytes.SplitN(body, []byte("\n"), 2)
	if len(lines) == 0 {
		return ""
	}
	line := strings.TrimSpace(string(lines[0]))
	if strings.HasPrefix(line, "--") {
		// 去掉首部的 "--" 即为 boundary
		return strings.TrimPrefix(line, "--")
	}
	return ""
}

// extractJSONKeys 递归提取 JSON 数据中所有字段名，支持任意深度嵌套和数组。
//
// 示例（扁平）：
//
//	{"user":"alice","age":18} → ["json:user", "json:age"]
//
// 示例（嵌套）：
//
//	{"user":{"id":1,"name":"alice"},"token":"abc"}
//	→ ["json:user", "json:user:id", "json:user:name", "json:token"]
//
// 数组处理：只取数组中第一个元素的结构（去重目的不关心数组长度和索引），
// 数组层级用 "[]" 标记。例如：
//
//	{"items":[{"id":1},{"id":2}]} → ["json:items", "json:items[]:id"]
func extractJSONKeys(body []byte) []string {
	var data interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil
	}
	// 使用 map 去重（同一路径可能从多处触达）
	keySet := make(map[string]struct{})
	collectJSONKeys(data, "json", keySet)

	var keys []string
	for k := range keySet {
		keys = append(keys, k)
	}
	return keys
}

// collectJSONKeys 递归遍历 JSON 解析后的 interface{} 树，收集所有字段路径到 keySet。
//
// 参数：
//   - v      : 当前节点值（可能是 map、slice、或基本类型）
//   - prefix : 当前节点在整棵树中的路径，用 ":" 分隔，初始值为 "json"
//   - keySet : 收集结果的 map，用 map 天然去重
func collectJSONKeys(v interface{}, prefix string, keySet map[string]struct{}) {
	switch val := v.(type) {
	case map[string]interface{}:
		// 对象节点：遍历每个字段，递归向下
		for k, child := range val {
			fullKey := prefix + ":" + k
			keySet[fullKey] = struct{}{}            // 记录当前层字段名
			collectJSONKeys(child, fullKey, keySet) // 继续向下递归
		}
	case []interface{}:
		// 数组节点：只取第一个元素的结构，用 "[]" 标记数组层级
		// 原因：数组元素的结构通常相同，取一个代表即可，无需关心索引
		if len(val) > 0 {
			collectJSONKeys(val[0], prefix+"[]", keySet)
		} else {
			// 空数组也记录，表示该字段存在但无内容
			keySet[prefix+"[]"] = struct{}{}
		}
		// 基本类型（string/number/bool/null）：无子字段，不做任何操作
		// prefix 已在上层记录，此处无需重复添加
	}
}

// extractXMLKeys 递归提取 XML 文档中所有节点的路径，支持嵌套节点和属性名。
//
// 路径规则：父子节点用 "." 连接，属性名用 "@" 连接到所属节点路径。
//
// 示例：
//
//	<root><user id="1"><name>alice</name></user></root>
//	→ ["xml:root", "xml:root.user", "xml:root.user@id", "xml:root.user.name"]
func extractXMLKeys(body []byte) []string {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	keySet := make(map[string]struct{})

	// stack 维护当前解析路径中各层节点名，用于构建完整路径
	// 例如解析到 <user> 时 stack = ["root", "user"]
	var stack []string

	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			// XML 格式有误时停止，已收集内容仍然有效
			break
		}

		switch t := token.(type) {
		case xml.StartElement:
			// 遇到开始标签，入栈并记录当前路径
			stack = append(stack, t.Name.Local)
			path := "xml:" + strings.Join(stack, ".")
			keySet[path] = struct{}{}

			// 同时提取该节点的所有属性名
			// 例如 <user id="1" role="admin"> → 记录 path@id 和 path@role
			for _, attr := range t.Attr {
				keySet[path+"@"+attr.Name.Local] = struct{}{}
			}

		case xml.EndElement:
			// 遇到结束标签，出栈，回到父节点层级
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}

	var keys []string
	for k := range keySet {
		keys = append(keys, k)
	}
	return keys
}

// extractGraphQLKeys 解析 GraphQL 请求体，提取结构字段名。
//
// GraphQL 的请求体通常是 JSON 格式，包含以下字段：
//   - query         : GraphQL 查询字符串（不解析 query 内部字段，只记录其存在）
//   - operationName : 操作名称
//   - variables     : 变量对象（提取变量的 Key）
//
// 例如：
//
//	{"query":"{ user { id } }","variables":{"userId":1,"token":"abc"}}
//	→ ["graphql:query", "graphql:var:userId", "graphql:var:token"]
func extractGraphQLKeys(body []byte) []string {
	// GraphQL 请求体本质上是一个 JSON 对象
	var gql struct {
		Query         string                 `json:"query"`
		OperationName string                 `json:"operationName"`
		Variables     map[string]interface{} `json:"variables"`
	}
	if err := json.Unmarshal(body, &gql); err == nil {
		var keys []string
		if gql.Query != "" {
			keys = append(keys, "graphql:query")
		}
		if gql.OperationName != "" {
			keys = append(keys, "graphql:operationName")
		}
		// 提取 variables 对象的所有顶层 Key
		for k := range gql.Variables {
			keys = append(keys, "graphql:var:"+k)
		}
		return keys
	}
	// 如果连 JSON 都解析不了，退回到 raw 标记
	return []string{"graphql:raw"}
}

// extractYAMLKeys 提取 YAML 文档中所有字段的路径（不依赖外部库）。
//
// 实现方式：逐行扫描，通过缩进深度维护路径栈。
// 路径规则：父子字段用 "." 连接，与 JSON/XML 保持一致。
//
// 示例：
//
//	server:
//	  host: localhost
//	  port: 8080
//	auth:
//	  token: abc
//
// → ["yaml:server", "yaml:server.host", "yaml:server.port", "yaml:auth", "yaml:auth.token"]
//
// 注意：此实现不解析 YAML 锚点、引用等高级特性，仅做结构层级的 Key 提取。
func extractYAMLKeys(body []byte) []string {
	keySet := make(map[string]struct{})
	lines := strings.Split(string(body), "\n")

	// frame 记录某一缩进层级对应的字段名
	type frame struct {
		indent int    // 该字段行的缩进空格数
		key    string // 字段名
	}
	var frames []frame // 路径栈，按缩进从浅到深排列

	for _, line := range lines {
		// 跳过空行和注释行
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// 无冒号的行不是 key: value 结构，跳过
		if !strings.Contains(trimmed, ":") {
			continue
		}

		indent := countLeadingSpaces(line) // 当前行缩进深度
		parts := strings.SplitN(trimmed, ":", 2)
		key := strings.TrimSpace(parts[0])

		// 跳过以 "-" 开头的列表项行（YAML 列表语法）
		if key == "" || strings.HasPrefix(key, "-") {
			continue
		}

		// 弹出所有缩进 >= 当前行的帧，保证 frames 中只保留祖先层级
		// 例如当前行缩进为 2，就弹出所有 indent >= 2 的帧
		for len(frames) > 0 && frames[len(frames)-1].indent >= indent {
			frames = frames[:len(frames)-1]
		}
		// 将当前字段入栈
		frames = append(frames, frame{indent, key})

		// 从栈中拼出完整路径，例如 ["server", "host"] → "yaml:server.host"
		parts2 := make([]string, len(frames))
		for i, f := range frames {
			parts2[i] = f.key
		}
		keySet["yaml:"+strings.Join(parts2, ".")] = struct{}{}
	}

	var keys []string
	for k := range keySet {
		keys = append(keys, k)
	}
	return keys
}

// countLeadingSpaces 计算字符串行首的缩进深度（空格数）。
// Tab 字符按 2 个空格计算（与常见 YAML 格式对齐）。
func countLeadingSpaces(s string) int {
	count := 0
	for _, c := range s {
		switch c {
		case ' ':
			count++
		case '\t':
			count += 2
		default:
			return count
		}
	}
	return count
}

// ────────────────────────────────────────────────────────────────────────────────
// 自动格式探测
// ────────────────────────────────────────────────────────────────────────────────

// extractByAutoDetect 在 Content-Type 为 text/plain 或缺失时，尝试按特征自动识别格式。
//
// 探测顺序（从最具特征性到最通用）：
//  1. 首字节为 '{' 或 '[' → 尝试 JSON 解析
//  2. 首字节为 '<'         → 尝试 XML 解析
//  3. 包含 '=' 且无空格    → 尝试 URL-encoded Form 解析
//  4. 以上均失败           → 对原始 Body 取哈希兜底
func extractByAutoDetect(body []byte) []string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}

	// 探测 JSON：JSON 对象或数组以 { 或 [ 开头
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if keys := extractJSONKeys(trimmed); len(keys) > 0 {
			return keys
		}
	}

	// 探测 XML：XML 文档以 < 开头
	if trimmed[0] == '<' {
		if keys := extractXMLKeys(trimmed); len(keys) > 0 {
			return keys
		}
	}

	// 探测 URL-encoded Form：包含 '=' 且不含空格（纯 key=value&key=value 格式）
	bodyStr := string(trimmed)
	if strings.Contains(bodyStr, "=") && !strings.Contains(bodyStr, " ") {
		if keys := extractFormKeys(trimmed); len(keys) > 0 {
			return keys
		}
	}

	// 兜底：无法识别格式，直接对整个 Body 取哈希
	// 相同内容仍能去重，不同内容视为不同请求
	h := sha256.Sum256(trimmed)
	return []string{fmt.Sprintf("raw:%x", h)}
}

// ────────────────────────────────────────────────────────────────────────────────
// 工具函数
// ────────────────────────────────────────────────────────────────────────────────

// getHeader 以大小写不敏感的方式从 headers map 中获取指定 Header 的值。
//
// 示例：getHeader(headers, "Content-Type") 可以匹配 "content-type"、"CONTENT-TYPE" 等。
// 若不存在则返回空字符串。
func getHeader(headers map[string]string, key string) string {
	key = strings.ToLower(key)
	for k, v := range headers {
		if strings.ToLower(k) == key {
			return v
		}
	}
	return ""
}

// mergeAndSort 合并两个字符串切片，去重后按字典序排序，返回新切片。
//
// 排序的目的：保证参数名相同但顺序不同的请求（如 ?a=1&b=2 与 ?b=2&a=1）
// 生成的指纹原文完全一致，从而得到相同的哈希。
func mergeAndSort(a, b []string) []string {
	keySet := make(map[string]struct{}, len(a)+len(b))
	for _, k := range a {
		keySet[k] = struct{}{}
	}
	for _, k := range b {
		keySet[k] = struct{}{}
	}

	result := make([]string, 0, len(keySet))
	for k := range keySet {
		result = append(result, k)
	}
	sort.Strings(result)
	return result
}
