package service

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// AccountExtraUnsupportedRequestFeatures 是账号声明自己承接不了的请求特征列表。
// 带有其中任一特征的请求在选号（含粘性会话）时跳过该账号，由同组其他账号承接或排队；
// 缺省或空列表表示不限。用于兜底上游与主上游能力不一致的场合。
const AccountExtraUnsupportedRequestFeatures = "unsupported_request_features"

// RequestFeatureOfficeDocument 表示请求体内联了 Office 文档（OOXML、旧版二进制、
// OpenDocument、RTF）。
const RequestFeatureOfficeDocument = "office_document"

const requestFeatureUnsupportedReason = "request_feature_unsupported"

var knownRequestFeatures = []string{RequestFeatureOfficeDocument}

// UnsupportedRequestFeatures 返回账号声明的不支持特征；未声明或只含未知值时返回 nil。
func (a *Account) UnsupportedRequestFeatures() []string {
	if a == nil || a.Extra == nil {
		return nil
	}
	var values []string
	switch raw := a.Extra[AccountExtraUnsupportedRequestFeatures].(type) {
	case []any:
		for _, item := range raw {
			if value, ok := item.(string); ok {
				values = append(values, value)
			}
		}
	case []string:
		values = raw
	}
	var features []string
	for _, known := range knownRequestFeatures {
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(value), known) {
				features = append(features, known)
				break
			}
		}
	}
	return features
}

type requestFeaturesCtxKey struct{}

// WithRequestFeatures 记录本次请求用到的特征，选号据此跳过声明不支持的账号。
// 没有特征时原样返回 ctx。
func WithRequestFeatures(ctx context.Context, features []string) context.Context {
	if len(features) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestFeaturesCtxKey{}, features)
}

// RequestFeaturesFromContext 返回 WithRequestFeatures 记录的特征。
func RequestFeaturesFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	features, _ := ctx.Value(requestFeaturesCtxKey{}).([]string)
	return features
}

// requestFeatureVetoReason 判定账号是否因本次请求的特征被排除。
func requestFeatureVetoReason(ctx context.Context, account *Account) (bool, string) {
	features := RequestFeaturesFromContext(ctx)
	if len(features) == 0 || account == nil {
		return false, ""
	}
	for _, unsupported := range account.UnsupportedRequestFeatures() {
		if slices.Contains(features, unsupported) {
			return true, requestFeatureUnsupportedReason
		}
	}
	return false, ""
}

// requestFeaturesSupportedBy 报告账号能否承接本次请求带的特征。不经过
// gatewaySchedulingModelSupported 的选号路径用它单独判。
func requestFeaturesSupportedBy(ctx context.Context, account *Account) bool {
	vetoed, _ := requestFeatureVetoReason(ctx, account)
	return !vetoed
}

// DetectRequestFeatures 从请求体识别选号需要知道的特征。对 Gemini 原生、Chat Completions、
// Responses、Messages 四种请求体通用。
//
// 识别按协议结构进行：只看真正承载附件的位置（见 requestBodyCarriesOfficeDocument），
// 正文、工具声明、工具调用的参数与结果里出现同样的字样不算。请求体顺着读一遍，不整体
// 反序列化，附件数据不复制，分配量与请求体大小无关。
//
// 识别不校验请求体，也不会让请求失败：请求体不是 JSON 对象时不报任何特征；读到不成 JSON
// 的地方就停，只报在那之前已经认出的附件。两种情况下请求都照常按没有该特征处理，是否
// 拒绝由各入口自己的校验决定。
func DetectRequestFeatures(body []byte) []string {
	if requestBodyCarriesOfficeDocument(body) {
		return []string{RequestFeatureOfficeDocument}
	}
	return nil
}

// Office 文档的 MIME。比较前已做 JSON 解码、去两侧空白、去掉分号后的参数，且不分 ASCII
// 字母的大小写。表里的值一律小写。
var (
	// 以这些前缀开头、后面还有子类型的都算。
	requestFeatureOfficeMediaTypeFamilies = [][]byte{
		[]byte("application/vnd.openxmlformats-officedocument."), // IANA：docx xlsx pptx，以及 dotx xltx potx ppsx 等
		[]byte("application/vnd.oasis.opendocument."),            // IANA：odt ods odp 及其模板
		[]byte("application/x-vnd.oasis.opendocument."),          // 上一行带 x- 的写法，类型探测库把它列为别名
		[]byte("application/vnd.ms-excel."),                      // IANA：sheet / template / addin 的 macroEnabled.12 等
		[]byte("application/vnd.ms-powerpoint."),                 // IANA：presentation / slideshow / template 的 macroEnabled.12 等
		[]byte("application/vnd.ms-word."),                       // IANA：document / template 的 macroEnabled.12
	}
	// 必须整个相等。
	requestFeatureOfficeMediaTypes = [][]byte{
		// IANA 登记的类型。
		[]byte("application/msword"),
		[]byte("application/vnd.ms-excel"),
		[]byte("application/vnd.ms-powerpoint"),
		[]byte("application/rtf"),
		[]byte("text/rtf"),
		// 未登记的别名，取自 freedesktop shared-mime-info 的 alias 表。
		[]byte("application/x-msword"),
		[]byte("application/vnd.ms-word"),
		[]byte("application/msword-template"),
		[]byte("application/msexcel"),
		[]byte("application/x-msexcel"),
		[]byte("application/powerpoint"),
		[]byte("application/mspowerpoint"),
		[]byte("application/x-mspowerpoint"),
	}
	// 文件名与链接路径的扩展名，不分 ASCII 字母的大小写。.dot 与 .pot 同时是 Graphviz 与
	// gettext 的扩展名，不收。
	requestFeatureOfficeExtensions = [][]byte{
		[]byte(".doc"), []byte(".docx"), []byte(".docm"), []byte(".dotx"), []byte(".dotm"),
		[]byte(".xls"), []byte(".xlsx"), []byte(".xlsm"), []byte(".xlsb"), []byte(".xlt"), []byte(".xltx"), []byte(".xltm"),
		[]byte(".ppt"), []byte(".pptx"), []byte(".pptm"), []byte(".pps"), []byte(".ppsx"), []byte(".ppsm"), []byte(".potx"), []byte(".potm"),
		[]byte(".odt"), []byte(".ods"), []byte(".odp"), []byte(".ott"), []byte(".ots"), []byte(".otp"),
		[]byte(".rtf"),
	}
	requestFeatureDataURLScheme = []byte("data:")
)

const (
	// 嵌套超过这个深度的内容不再往里看。
	requestFeatureMaxDepth = 32
	// 键名、MIME 与 data URL 开头、文件名与链接各自最多解码这么多字节的原文。附件数据再大，
	// 被读出来的也只有开头这一段。前两项按最长的键名和类型逐字符写成 \uXXXX 也放得下来定。
	requestFeatureMaxKeyBytes       = 256
	requestFeatureMaxMediaTypeBytes = 1024
	requestFeatureMaxNameBytes      = 4096
)

// requestFeatureNode 是扫描时所在对象的种类，决定其中哪些键有意义。没列出的键一律跳过。
type requestFeatureNode int

const (
	// 请求体本身，或包着它的一层（request、generateContentRequest、requests[]）。
	// 只进入承载对话内容的字段：contents、messages、input、content、systemInstruction。
	requestFeatureNodeRoot requestFeatureNode = iota
	// 一条消息、一个 Responses 条目或一个内容块。它们之间通过 parts、content、output 嵌套。
	requestFeatureNodePart
	// 描述一个附件的对象：inlineData、fileData、file、input_file、source、image_url 等。
	requestFeatureNodeAttachment
	// Gemini 的 functionResponse：response 是工具返回的任意 JSON，只有 parts 里才是附件。
	requestFeatureNodeFunctionResponse
)

// requestFeatureObjectState 记录一个对象里要等看完所有键才能下结论的线索。
type requestFeatureObjectState struct {
	attachment bool // 内容块自己就是或带着一个附件
	named      bool // name 的值带 Office 扩展名
	dataURL    bool // data / file_data 是 Office 类型的 data URL
	plainText  bool // 附件对象的 type 是 text，data 是正文
}

type requestFeatureScanner struct {
	body []byte
}

// requestBodyCarriesOfficeDocument 报告请求体是否在附件位置带了 Office 文档
// （OOXML、旧版二进制、OpenDocument、RTF）。算作附件位置的有：
//
//   - Gemini：parts[] 里的 inlineData / inline_data、fileData / file_data（mimeType、
//     fileUri 的扩展名、displayName），以及 functionResponse.parts 里的同类对象；
//   - Chat Completions：content[] 里的 file、input_file 对象（file_data、filename）和
//     image_url（data URL 或链接）；
//   - Responses：content[] 与 function_call_output.output[] 里 input_file 的 filename、
//     file_data、file_url，以及 input_image 的 image_url；
//   - Messages：document / image 块的 source（media_type、data、url），包括嵌在
//     tool_result.content 与 source.content 里的块。
//
// 判据是 MIME 字段或 data URL 的类型在上面的表里，或文件名、链接路径的扩展名在表里。
// 只给了 file_id 的附件看不出类型，不算。
func requestBodyCarriesOfficeDocument(body []byte) bool {
	s := requestFeatureScanner{body: body}
	i := s.skipSpace(0)
	if i >= len(body) || body[i] != '{' {
		return false
	}
	_, found := s.object(i, 0, requestFeatureNodeRoot)
	return found
}

func (s *requestFeatureScanner) skipSpace(i int) int {
	for i < len(s.body) {
		switch s.body[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// stringEnd 接收字符串开头引号的位置，返回结尾引号的位置；没有结尾时返回 -1。
// 附件数据这样的长串不逐字节检查：先找下一个引号，再数它前面的反斜杠。碰到转义的引号
// 说明这一带转义密集（比如正文里套着 JSON），接下来的一小段改成逐字节走，免得每个引号
// 都重新找一次。
func (s *requestFeatureScanner) stringEnd(open int) int {
	const escapedStretch = 64
	body := s.body
	for from := open + 1; from < len(body); {
		offset := bytes.IndexByte(body[from:], '"')
		if offset < 0 {
			return -1
		}
		quote := from + offset
		backslashes := 0
		for at := quote - 1; at > open && body[at] == '\\'; at-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return quote
		}
		from = quote + 1
		for stop := min(from+escapedStretch, len(body)); from < stop; from++ {
			if body[from] == '"' {
				return from
			}
			if body[from] == '\\' {
				from++
			}
		}
	}
	return -1
}

// skipValue 跳过从 i 开始的一个 JSON 值，返回它之后的位置；值不完整时返回 -1。
// 对象与数组只数括号，不看内容，所以不受嵌套深度影响。
func (s *requestFeatureScanner) skipValue(i int) int {
	body := s.body
	if i >= len(body) {
		return -1
	}
	switch body[i] {
	case '"':
		end := s.stringEnd(i)
		if end < 0 {
			return -1
		}
		return end + 1
	case '{', '[':
		depth := 0
		for ; i < len(body); i++ {
			switch body[i] {
			case '"':
				end := s.stringEnd(i)
				if end < 0 {
					return -1
				}
				i = end
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return -1
	default:
		start := i
		for i < len(body) && body[i] > ' ' && body[i] != ',' && body[i] != '}' && body[i] != ']' {
			i++
		}
		if i == start {
			return -1
		}
		return i
	}
}

// stringValue 返回从 i 开始的字符串值两个引号之间的原始字节和它之后的位置；
// 值不是字符串时 ok 为 false，next 是跳过该值之后的位置。
func (s *requestFeatureScanner) stringValue(i int) (raw []byte, next int, ok bool) {
	if s.body[i] != '"' {
		return nil, s.skipValue(i), false
	}
	end := s.stringEnd(i)
	if end < 0 {
		return nil, -1, false
	}
	return s.body[i+1 : end], end + 1, true
}

// object 扫描从 i 开始的对象，返回它之后的位置以及是否认出了 Office 文档。
// 认出后立即返回；对象不成 JSON 时返回 -1，整个扫描到此为止。
func (s *requestFeatureScanner) object(i, depth int, node requestFeatureNode) (int, bool) {
	body := s.body
	var state requestFeatureObjectState
	i = s.skipSpace(i + 1)
	if i < len(body) && body[i] == '}' {
		return i + 1, false
	}
	for {
		if i >= len(body) || body[i] != '"' {
			return -1, false
		}
		keyEnd := s.stringEnd(i)
		if keyEnd < 0 {
			return -1, false
		}
		key, _ := requestFeatureDecodeString(body[i+1:keyEnd], requestFeatureMaxKeyBytes)
		i = s.skipSpace(keyEnd + 1)
		if i >= len(body) || body[i] != ':' {
			return -1, false
		}
		i = s.skipSpace(i + 1)
		if i >= len(body) {
			return -1, false
		}
		next, found := s.member(key, i, depth, node, &state)
		if found {
			return next, true
		}
		if next < 0 {
			return -1, false
		}
		i = s.skipSpace(next)
		if i >= len(body) {
			return -1, false
		}
		switch body[i] {
		case ',':
			i = s.skipSpace(i + 1)
		case '}':
			switch node {
			case requestFeatureNodePart:
				return i + 1, state.named && state.attachment
			case requestFeatureNodeAttachment:
				return i + 1, state.dataURL && !state.plainText
			}
			return i + 1, false
		default:
			return -1, false
		}
	}
}

// list 扫描从 i 开始的值：数组里的每个对象，或单独一个对象，按 node 的规则看；其余跳过。
func (s *requestFeatureScanner) list(i, depth int, node requestFeatureNode) (int, bool) {
	body := s.body
	if depth >= requestFeatureMaxDepth || (body[i] != '{' && body[i] != '[') {
		return s.skipValue(i), false
	}
	if body[i] == '{' {
		return s.object(i, depth+1, node)
	}
	i = s.skipSpace(i + 1)
	if i < len(body) && body[i] == ']' {
		return i + 1, false
	}
	for {
		if i >= len(body) {
			return -1, false
		}
		next := 0
		if body[i] == '{' {
			var found bool
			if next, found = s.object(i, depth+1, node); found {
				return next, true
			}
		} else {
			next = s.skipValue(i)
		}
		if next < 0 {
			return -1, false
		}
		i = s.skipSpace(next)
		if i >= len(body) {
			return -1, false
		}
		switch body[i] {
		case ',':
			i = s.skipSpace(i + 1)
		case ']':
			return i + 1, false
		default:
			return -1, false
		}
	}
}

// member 处理对象的一个键值：i 是值的开头，返回值之后的位置以及是否认出了 Office 文档。
func (s *requestFeatureScanner) member(key []byte, i, depth int, node requestFeatureNode, state *requestFeatureObjectState) (int, bool) {
	switch node {
	case requestFeatureNodeRoot:
		switch string(key) {
		case "contents", "messages", "input", "content", "systemInstruction", "system_instruction":
			return s.list(i, depth, requestFeatureNodePart)
		case "request", "requests", "generateContentRequest", "generate_content_request":
			return s.list(i, depth, requestFeatureNodeRoot)
		}

	case requestFeatureNodeFunctionResponse:
		if string(key) == "parts" {
			return s.list(i, depth, requestFeatureNodePart)
		}

	case requestFeatureNodePart:
		switch string(key) {
		case "parts", "content", "output":
			return s.list(i, depth, requestFeatureNodePart)
		case "functionResponse", "function_response":
			if s.body[i] == '{' {
				return s.list(i, depth, requestFeatureNodeFunctionResponse)
			}
		case "inlineData", "inline_data", "fileData", "file", "input_file", "source":
			if s.body[i] == '{' {
				state.attachment = true
				return s.list(i, depth, requestFeatureNodeAttachment)
			}
		case "file_data":
			// Gemini 的 file_data 是对象，Responses 的 file_data 是 data URL 或裸 Base64。
			state.attachment = true
			if s.body[i] == '{' {
				return s.list(i, depth, requestFeatureNodeAttachment)
			}
			raw, next, ok := s.stringValue(i)
			return next, ok && requestFeatureOfficeDataURL(raw)
		case "image_url", "file_url":
			state.attachment = true
			if s.body[i] == '{' {
				return s.list(i, depth, requestFeatureNodeAttachment)
			}
			raw, next, ok := s.stringValue(i)
			return next, ok && requestFeatureOfficeURL(raw)
		case "file_id":
			state.attachment = true
		case "type":
			raw, next, ok := s.stringValue(i)
			if ok {
				value, _ := requestFeatureDecodeString(raw, requestFeatureMaxKeyBytes)
				switch string(value) {
				case "file", "input_file", "document":
					state.attachment = true
				}
			}
			return next, false
		case "mimeType", "mime_type", "media_type":
			raw, next, ok := s.stringValue(i)
			return next, ok && requestFeatureOfficeMediaTypeValue(raw)
		case "filename", "file_name", "displayName", "display_name":
			raw, next, ok := s.stringValue(i)
			return next, ok && requestFeatureOfficeFileNameValue(raw)
		case "name":
			// 消息的 name 是说话人，工具调用的 name 是工具名；只有内容块本身是附件时才是文件名。
			raw, next, ok := s.stringValue(i)
			if ok && requestFeatureOfficeFileNameValue(raw) {
				state.named = true
			}
			return next, false
		}

	case requestFeatureNodeAttachment:
		switch string(key) {
		case "mimeType", "mime_type", "media_type":
			raw, next, ok := s.stringValue(i)
			return next, ok && requestFeatureOfficeMediaTypeValue(raw)
		case "filename", "file_name", "displayName", "display_name", "name":
			raw, next, ok := s.stringValue(i)
			return next, ok && requestFeatureOfficeFileNameValue(raw)
		case "url", "file_url", "fileUri", "file_uri":
			raw, next, ok := s.stringValue(i)
			return next, ok && requestFeatureOfficeURL(raw)
		case "data", "file_data":
			// Messages 的纯文本文档（source.type 为 text）把正文放在 data 里，要等看到 type 再定。
			raw, next, ok := s.stringValue(i)
			if ok && requestFeatureOfficeDataURL(raw) {
				state.dataURL = true
			}
			return next, false
		case "type":
			raw, next, ok := s.stringValue(i)
			if ok {
				if value, _ := requestFeatureDecodeString(raw, requestFeatureMaxKeyBytes); string(value) == "text" {
					state.plainText = true
				}
			}
			return next, false
		case "content":
			// Messages 的 source.type 为 content 时，这里是一组内容块。
			return s.list(i, depth, requestFeatureNodePart)
		}
	}
	return s.skipValue(i), false
}

// requestFeatureDecodeString 对字符串值两个引号之间的原始字节做 JSON 解码，最多取 limit
// 字节的原文；complete 报告是否取完。没有转义时直接返回原切片，不复制。
func requestFeatureDecodeString(raw []byte, limit int) (decoded []byte, complete bool) {
	complete = len(raw) <= limit
	if !complete {
		raw = raw[:limit]
	}
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw, complete
	}
	decoded = make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			decoded = append(decoded, raw[i])
			continue
		}
		i++
		if i >= len(raw) {
			// 截断处正好落在转义中间。
			return decoded, false
		}
		switch raw[i] {
		case 'b':
			decoded = append(decoded, '\b')
		case 'f':
			decoded = append(decoded, '\f')
		case 'n':
			decoded = append(decoded, '\n')
		case 'r':
			decoded = append(decoded, '\r')
		case 't':
			decoded = append(decoded, '\t')
		case 'u':
			r, size := requestFeatureDecodeHex4(raw[i+1:])
			if size == 0 {
				return decoded, false
			}
			i += size
			if utf16.IsSurrogate(r) {
				// 与 encoding/json 一致：后面紧跟着能配成一对的 \uXXXX 才一起读掉，否则这半个
				// 代理记成 U+FFFD，后面的转义照常另算。
				pair := utf8.RuneError
				if i+2 < len(raw) && raw[i+1] == '\\' && raw[i+2] == 'u' {
					if low, lowSize := requestFeatureDecodeHex4(raw[i+3:]); lowSize > 0 {
						if pair = utf16.DecodeRune(r, low); pair != utf8.RuneError {
							i += 2 + lowSize
						}
					}
				}
				r = pair
			}
			decoded = utf8.AppendRune(decoded, r)
		default:
			// \" \\ \/，以及不合规的转义，都取反斜杠后面的那个字节。
			decoded = append(decoded, raw[i])
		}
	}
	return decoded, complete
}

func requestFeatureDecodeHex4(hex []byte) (rune, int) {
	if len(hex) < 4 {
		return 0, 0
	}
	var r rune
	for _, c := range hex[:4] {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, 0
		}
	}
	return r, 4
}

func requestFeatureOfficeMediaTypeValue(raw []byte) bool {
	value, _ := requestFeatureDecodeString(raw, requestFeatureMaxMediaTypeBytes)
	return requestFeatureOfficeMediaType(value)
}

// requestFeatureOfficeMediaType 判断一个已解码的 MIME（可带参数）是否是 Office 类型。
func requestFeatureOfficeMediaType(value []byte) bool {
	if semicolon := bytes.IndexByte(value, ';'); semicolon >= 0 {
		value = value[:semicolon]
	}
	value = bytes.TrimSpace(value)
	for _, mediaType := range requestFeatureOfficeMediaTypes {
		if requestFeatureEqualFold(value, mediaType) {
			return true
		}
	}
	for _, family := range requestFeatureOfficeMediaTypeFamilies {
		if len(value) > len(family) && requestFeatureEqualFold(value[:len(family)], family) {
			return requestFeatureMediaTypeTokens(value[len(family):])
		}
	}
	return false
}

// requestFeatureEqualFold 报告 value 与全小写的 lower 是否只差 ASCII 字母的大小写。MIME、
// data: 和扩展名里不分大小写的只有 ASCII 字母；bytes.EqualFold 按 Unicode 折叠，会把
// U+017F（长 s）、U+212A（开尔文符号）也当成 s、k。
func requestFeatureEqualFold(value, lower []byte) bool {
	if len(value) != len(lower) {
		return false
	}
	for i, c := range value {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func requestFeatureMediaTypeTokens(value []byte) bool {
	for _, b := range value {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '.' || b == '-' || b == '+' || b == '_') {
			return false
		}
	}
	return true
}

// requestFeatureOfficeDataURL 判断一个字符串值是否是 Office 类型的 data URL。只解码开头
// 放得下类型的一段，后面的数据不读。裸 Base64 不是 data URL，返回 false。
func requestFeatureOfficeDataURL(raw []byte) bool {
	value, _ := requestFeatureDecodeString(raw, requestFeatureMaxMediaTypeBytes)
	return requestFeatureOfficeDataURLPrefix(value)
}

func requestFeatureOfficeDataURLPrefix(value []byte) bool {
	mediaType, ok := requestFeatureDataURLMediaType(value)
	return ok && requestFeatureOfficeMediaType(mediaType)
}

// requestFeatureDataURLMediaType 取出 data URL 里的类型；value 不是 data URL，或类型还没
// 写完就到头了，ok 为 false。
func requestFeatureDataURLMediaType(value []byte) (mediaType []byte, ok bool) {
	value = bytes.TrimLeft(value, " \t\r\n")
	if len(value) < len(requestFeatureDataURLScheme) || !requestFeatureEqualFold(value[:len(requestFeatureDataURLScheme)], requestFeatureDataURLScheme) {
		return nil, false
	}
	value = value[len(requestFeatureDataURLScheme):]
	end := bytes.IndexAny(value, ";,")
	if end < 0 {
		return nil, false
	}
	return value[:end], true
}

func requestFeatureOfficeFileNameValue(raw []byte) bool {
	name, complete := requestFeatureDecodeString(raw, requestFeatureMaxNameBytes)
	return complete && requestFeatureOfficeFileName(name)
}

// requestFeatureOfficeFileName 判断一个已解码的文件名是否带 Office 扩展名。
func requestFeatureOfficeFileName(name []byte) bool {
	name = bytes.TrimSpace(name)
	dot := bytes.LastIndexByte(name, '.')
	if dot < 0 {
		return false
	}
	for _, extension := range requestFeatureOfficeExtensions {
		if requestFeatureEqualFold(name[dot:], extension) {
			return true
		}
	}
	return false
}

// requestFeatureOfficeURL 判断一个附件链接是否指向 Office 文档：它是 Office 类型的
// data URL，或路径的扩展名在表里。路径最后一段没有扩展名时（如 /download?file=a.docx）
// 改看查询串的结尾。
func requestFeatureOfficeURL(raw []byte) bool {
	value, complete := requestFeatureDecodeString(raw, requestFeatureMaxNameBytes)
	if _, isDataURL := requestFeatureDataURLMediaType(value); isDataURL {
		return requestFeatureOfficeDataURLPrefix(value)
	}
	if fragment := bytes.IndexByte(value, '#'); fragment >= 0 {
		value, complete = value[:fragment], true
	}
	path, query := value, -1
	if query = bytes.IndexByte(value, '?'); query >= 0 {
		path = value[:query]
	} else if !complete {
		// 路径还没结束就超过了解码上限。
		return false
	}
	segment := path[bytes.LastIndexByte(path, '/')+1:]
	if bytes.IndexByte(segment, '.') >= 0 {
		return requestFeatureOfficeFileName(segment)
	}
	return query >= 0 && complete && requestFeatureOfficeFileName(value)
}
