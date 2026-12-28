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
// 识别有两条线（见 requestBodyCarriesOfficeDocument）。写出来的类型、文件名和链接按协议
// 结构看：只看真正承载附件的位置，正文、工具声明、工具调用的参数与结果里出现同样的字样
// 不算。数据本身按内容看：任何位置的字符串值，开头是 Office 文档的 Base64 就算，不管它
// 放在哪个键下面、旁边写的是什么类型。请求体顺着读一遍，不整体反序列化，附件数据不
// 复制，分配量与请求体大小无关。
//
// 两条线的取舍不一样，是因为认错的代价不一样：多认了，这个请求只是不去兜底上游；漏认了，
// 文档会被交给读不了它的上游。所以拿不准时算有；但只是提到文件名或类型的文字不算，否则
// 谈论文档的对话都去不了兜底上游。
//
// 识别不校验请求体，也不会让请求失败：请求体不是 JSON 对象时不报任何特征（最前面的一个
// UTF-8 BOM 跳过不算）；读到不成 JSON 的地方就停，只报在那之前已经认出的附件。两种情况
// 下请求都照常按没有该特征处理，是否拒绝由各入口自己的校验决定。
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
	requestFeatureUTF8BOM       = []byte("\xEF\xBB\xBF")
)

// 内容嗅探认的文件开头（见 requestFeatureOfficePayload）。
var (
	// OLE 复合文件：doc xls ppt，加密过的 OOXML 也装在里面。msg、msi 等用的是同一种容器，
	// 从开头分不出来，一并算。
	requestFeatureOLEMagic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	requestFeatureRTFMagic = []byte(`{\rtf`)
	// ZIP 的本地文件头。OOXML 与 OpenDocument 都是 ZIP，jar、apk、epub 和普通压缩包也是，
	// 要看第一个条目才分得开。
	requestFeatureZipMagic = []byte("PK\x03\x04")
	// OOXML（OPC 包）第一个条目的名字：整个等于第一项，或以后面某一项开头。不分 ASCII 字母的
	// 大小写，表里的值一律小写。
	requestFeatureOPCContentTypes = []byte("[content_types].xml")
	requestFeatureOPCDirectories  = [][]byte{
		[]byte("_rels/"), []byte("docprops/"), []byte("word/"), []byte("xl/"), []byte("ppt/"), []byte("customxml/"),
	}
	// OpenDocument 的第一个条目叫 mimetype，不压缩，内容就是文档的类型。epub 也有这个条目，
	// 内容是 application/epub+zip。
	requestFeatureODFMimetypeEntry   = []byte("mimetype")
	requestFeatureODFMediaTypeFamily = []byte("application/vnd.oasis.opendocument")
)

const (
	// 嵌套超过这个深度的内容不再往里看。
	requestFeatureMaxDepth = 32
	// 键名、MIME 与 data URL 开头、文件名与链接各自最多解码这么多字节的原文。附件数据再大，
	// 被读出来的也只有开头这一段。前两项按最长的键名和类型逐字符写成 \uXXXX 也放得下来定。
	requestFeatureMaxKeyBytes       = 256
	requestFeatureMaxMediaTypeBytes = 1024
	requestFeatureMaxNameBytes      = 4096
	// 扫描器认识的键里最长的是 generate_content_request，24 个字节。
	requestFeatureMaxKnownKeyBytes = 32
	// 内容嗅探对每个字符串只读开头这么多字节的原文：开头的空白、data URL 的头和 Base64 都算
	// 在里面。Base64 最多解出 requestFeatureMaxPayloadBytes 字节，够放 ZIP 的第一个本地文件头
	// （30 字节）、条目的名字和 mimetype 条目的内容。
	requestFeatureMaxPayloadHeadBytes = 2048
	requestFeatureMaxPayloadBytes     = 512
	// 长的字符串先只看开头这么多字节，见 requestFeatureOfficePayloadStart。
	requestFeaturePayloadProbeBytes = 64
	// 最短的开头是 RTF 的 5 个字节，写成 Base64 要 7 个字符。
	requestFeatureMinPayloadChars = 7
	// ZIP 本地文件头里条目名之前的部分。
	requestFeatureZipHeaderBytes = 30
)

// requestFeatureNode 是扫描时所在对象的种类，决定其中哪些键有意义。没列出的键一律跳过。
//
// 键名不分 ASCII 字母的大小写：网关自己做协议转换时用 encoding/json 把请求体解进结构体，
// 它匹配字段名不分大小写，所以 InlineData、File_Data、Messages 到了上游一样是附件。下面
// 和 member 里的键名一律按小写写。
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

// requestBodyCarriesOfficeDocument 报告请求体是否带了 Office 文档（OOXML、旧版二进制、
// OpenDocument、RTF）。满足下面任何一条就算。
//
// 一、附件位置上写着 Office 的类型或文件名。算作附件位置的有：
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
// 键名不分 ASCII 字母的大小写（见 requestFeatureNode），上面写的是各协议文档里的写法。
//
// 二、任何位置的字符串值，开头是 Office 文档的 Base64（见 requestFeatureSniffPayload）。
// 这一条不看结构：不认识的键、写错的键、嵌套超过深度上限的内容、工具的参数和结果里的
// 字符串都看，键本身不看。它管的是类型写成 application/octet-stream、application/zip、
// 写错或没写的附件，以及放在扫描器不认识的位置上的附件。
//
// 认不出来的：只给了 file_id 的附件，看不出类型；数据不在字符串开头的，比如套在一段 JSON
// 文本里的附件、正文中间贴的 Base64；不是 Base64 的，比如直接贴进正文的 RTF 源码。
func requestBodyCarriesOfficeDocument(body []byte) bool {
	// 有的客户端在请求体最前面放一个 UTF-8 的 BOM。
	body = bytes.TrimPrefix(body, requestFeatureUTF8BOM)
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
// 对象与数组只数括号，不按协议结构看，所以不受嵌套深度影响。跳过的内容里，每个字符串值
// 照样做内容嗅探（见 requestFeatureOfficePayload），认出 Office 文档时 found 为 true：
// 没列出的键、写错的键、attachments 数组、video_url、MCP 资源的 blob 都落在这里。
func (s *requestFeatureScanner) skipValue(i int) (next int, found bool) {
	body := s.body
	if i >= len(body) {
		return -1, false
	}
	switch body[i] {
	case '"':
		end := s.stringEnd(i)
		if end < 0 {
			return -1, false
		}
		return end + 1, requestFeatureOfficePayloadValue(body[i+1 : end])
	case '{', '[':
		depth := 0
		for ; i < len(body); i++ {
			switch body[i] {
			case '"':
				end := s.stringEnd(i)
				if end < 0 {
					return -1, false
				}
				// 这里不知道自己在对象里还是数组里。后面跟着冒号的是键，不嗅探；后面什么都没有
				// 时请求体是断的，分不出来，也不嗅探，免得截断的请求体比完整的多认出东西。
				if raw := body[i+1 : end]; requestFeatureMayBePayload(raw) {
					if after := s.skipSpace(end + 1); after < len(body) && body[after] != ':' && requestFeatureOfficePayloadStart(raw) {
						return end + 1, true
					}
				}
				i = end
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, false
				}
			}
		}
		return -1, false
	default:
		start := i
		for i < len(body) && body[i] > ' ' && body[i] != ',' && body[i] != '}' && body[i] != ']' {
			i++
		}
		if i == start {
			return -1, false
		}
		return i, false
	}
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
		return s.skipValue(i)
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
		var next int
		var found bool
		if body[i] == '{' {
			next, found = s.object(i, depth+1, node)
		} else {
			next, found = s.skipValue(i)
		}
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
		case ']':
			return i + 1, false
		default:
			return -1, false
		}
	}
}

// member 处理对象的一个键值：i 是值的开头，返回值之后的位置以及是否认出了 Office 文档。
// 值是字符串时先做内容嗅探，再按所在的位置看它是不是类型、文件名或链接；值是对象或数组时
// 按键名决定往里走还是跳过。键名不分 ASCII 字母的大小写。
func (s *requestFeatureScanner) member(key []byte, i, depth int, node requestFeatureNode, state *requestFeatureObjectState) (int, bool) {
	var folded [requestFeatureMaxKnownKeyBytes]byte
	key = requestFeatureFoldKey(folded[:0], key)
	body := s.body
	if body[i] == '"' {
		end := s.stringEnd(i)
		if end < 0 {
			return -1, false
		}
		raw := body[i+1 : end]
		return end + 1, requestFeatureOfficePayloadValue(raw) || requestFeatureStringMember(key, raw, node, state)
	}
	switch node {
	case requestFeatureNodeRoot:
		switch string(key) {
		case "contents", "messages", "input", "content", "systeminstruction", "system_instruction":
			return s.list(i, depth, requestFeatureNodePart)
		case "request", "requests", "generatecontentrequest", "generate_content_request":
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
		case "functionresponse", "function_response":
			if body[i] == '{' {
				return s.list(i, depth, requestFeatureNodeFunctionResponse)
			}
		case "inlinedata", "inline_data", "filedata", "file", "input_file", "source":
			if body[i] == '{' {
				state.attachment = true
				return s.list(i, depth, requestFeatureNodeAttachment)
			}
		case "file_data", "image_url", "file_url":
			// Gemini 的 file_data 是对象；Responses 的 file_data、image_url、file_url 是字符串，
			// 在 requestFeatureStringMember 里看。
			state.attachment = true
			if body[i] == '{' {
				return s.list(i, depth, requestFeatureNodeAttachment)
			}
		case "file_id":
			state.attachment = true
		}

	case requestFeatureNodeAttachment:
		if string(key) == "content" {
			// Messages 的 source.type 为 content 时，这里是一组内容块。
			return s.list(i, depth, requestFeatureNodePart)
		}
	}
	return s.skipValue(i)
}

// requestFeatureFoldKey 返回 key 把 ASCII 大写字母换成小写之后的样子，要换时写进 dst。键名
// 不分大小写的只有 ASCII 字母：U+017F（长 s）、U+212A（开尔文符号）这样的字符不动，
// 含它们的键不会被当成认识的键。比认识的键都长的不用看，原样返回。
func requestFeatureFoldKey(dst, key []byte) []byte {
	if len(key) > cap(dst) {
		return key
	}
	for i, c := range key {
		if c >= 'A' && c <= 'Z' {
			dst = append(dst, key[:i]...)
			for _, c := range key[i:] {
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				dst = append(dst, c)
			}
			return dst
		}
	}
	return key
}

// requestFeatureStringMember 处理值是字符串的键值：key 已经换成小写，raw 是两个引号之间的
// 原始字节。返回是否认出了 Office 文档；要等对象看完才能下结论的线索记在 state 里。
func requestFeatureStringMember(key, raw []byte, node requestFeatureNode, state *requestFeatureObjectState) bool {
	switch node {
	case requestFeatureNodePart:
		switch string(key) {
		case "file_data":
			// Responses 的 file_data 是 data URL 或裸 Base64。
			state.attachment = true
			return requestFeatureOfficeDataURL(raw)
		case "image_url", "file_url":
			state.attachment = true
			return requestFeatureOfficeURL(raw)
		case "file_id":
			state.attachment = true
		case "type":
			value, _ := requestFeatureDecodeString(raw, requestFeatureMaxKeyBytes)
			switch string(value) {
			case "file", "input_file", "document":
				state.attachment = true
			}
		case "mimetype", "mime_type", "media_type":
			return requestFeatureOfficeMediaTypeValue(raw)
		case "filename", "file_name", "displayname", "display_name":
			return requestFeatureOfficeFileNameValue(raw)
		case "name":
			// 消息的 name 是说话人，工具调用的 name 是工具名；只有内容块本身是附件时才是文件名。
			if requestFeatureOfficeFileNameValue(raw) {
				state.named = true
			}
		}

	case requestFeatureNodeAttachment:
		switch string(key) {
		case "mimetype", "mime_type", "media_type":
			return requestFeatureOfficeMediaTypeValue(raw)
		case "filename", "file_name", "displayname", "display_name", "name":
			return requestFeatureOfficeFileNameValue(raw)
		case "url", "file_url", "fileuri", "file_uri":
			return requestFeatureOfficeURL(raw)
		case "data", "file_data":
			// Messages 的纯文本文档（source.type 为 text）把正文放在 data 里，要等看到 type 再定。
			if requestFeatureOfficeDataURL(raw) {
				state.dataURL = true
			}
		case "type":
			if value, _ := requestFeatureDecodeString(raw, requestFeatureMaxKeyBytes); string(value) == "text" {
				state.plainText = true
			}
		}
	}
	return false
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
	decoded, whole := requestFeatureAppendUnescaped(make([]byte, 0, len(raw)), raw)
	return decoded, complete && whole
}

// requestFeatureAppendUnescaped 把 raw 做 JSON 解码后接到 dst 后面。解出来的不会比 raw 长，
// dst 留够 len(raw) 的容量就不会另行分配。raw 断在一个转义中间时 whole 为 false。
func requestFeatureAppendUnescaped(dst, raw []byte) (decoded []byte, whole bool) {
	decoded = dst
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
	return decoded, true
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

// requestFeaturePayloadFirstByte 标出内容嗅探要往下看的字符串的第一个字节：认的三种文件开头
// 写成 Base64 分别以 0、e、U 起头，前面只可能有空白或 data URL 的头，第一个字节也可能是
// 转义。其余的字符串不解码就排除了。
var requestFeaturePayloadFirstByte = [256]bool{
	'0': true, 'e': true, 'U': true, 'd': true, 'D': true, '\\': true, ' ': true, '\t': true, '\r': true, '\n': true,
}

func requestFeatureMayBePayload(raw []byte) bool {
	return len(raw) >= requestFeatureMinPayloadChars && requestFeaturePayloadFirstByte[raw[0]]
}

// requestFeatureOfficePayloadValue 对一个字符串值（两个引号之间的原始字节）做内容嗅探，
// 报告它的开头是不是 Office 文档的 Base64（规则见 requestFeatureSniffPayload）。
func requestFeatureOfficePayloadValue(raw []byte) bool {
	return requestFeatureMayBePayload(raw) && requestFeatureOfficePayloadStart(raw)
}

// requestFeatureOfficePayloadStart 是 requestFeatureOfficePayloadValue 里要往下看的那一半。
// 只读开头 requestFeatureMaxPayloadHeadBytes 字节的原文，解码用栈上的缓冲区，不分配。
//
// 长的字符串先只看开头 requestFeaturePayloadProbeBytes 字节：正文、图片这些到这里就有结论
// 了，不必把整段开头解出来。这一步只是省事，结论和直接看整段开头一样。
func requestFeatureOfficePayloadStart(raw []byte) bool {
	var buffer [requestFeaturePayloadProbeBytes]byte
	if len(raw) <= len(buffer) {
		return requestFeatureSniffEscaped(buffer[:0], raw, false) == requestFeaturePayloadOffice
	}
	switch requestFeatureSniffEscaped(buffer[:0], raw[:len(buffer)], true) {
	case requestFeaturePayloadOffice:
		return true
	case requestFeaturePayloadOther:
		return false
	}
	return requestFeatureOfficePayloadHead(raw[:min(len(raw), requestFeatureMaxPayloadHeadBytes)])
}

func requestFeatureOfficePayloadHead(head []byte) bool {
	var buffer [requestFeatureMaxPayloadHeadBytes]byte
	return requestFeatureSniffEscaped(buffer[:0], head, false) == requestFeaturePayloadOffice
}

// requestFeatureSniffEscaped 对还没做 JSON 解码的一段开头做内容嗅探，partial 的含义同
// requestFeatureSniffPayload。有转义时解到 dst 里再看，dst 的容量不能小于 len(raw)；第一个
// 转义之前的那一段不用解码，够下结论就不解了。
func requestFeatureSniffEscaped(dst, raw []byte, partial bool) requestFeaturePayloadVerdict {
	escape := bytes.IndexByte(raw, '\\')
	if escape < 0 {
		return requestFeatureSniffPayload(raw, partial)
	}
	if verdict := requestFeatureSniffPayload(raw[:escape], true); verdict != requestFeaturePayloadUnknown {
		return verdict
	}
	decoded, _ := requestFeatureAppendUnescaped(dst, raw)
	return requestFeatureSniffPayload(decoded, partial)
}

type requestFeaturePayloadVerdict int

const (
	requestFeaturePayloadOther   requestFeaturePayloadVerdict = iota // 不是 Office 文档
	requestFeaturePayloadOffice                                      // 是
	requestFeaturePayloadUnknown                                     // 给进来的这一段还不够下结论
)

// requestFeatureSniffPayload 判断一个已解码的字符串开头是不是 Office 文档的 Base64：可以先有
// 空白，可以带 data URL 的头（头里写的类型不看，写错、没写、写成 application/zip 或
// application/octet-stream 都一样），第一个逗号之后是数据。认三种文件开头：
//
//   - OLE 复合文件的 8 字节签名；
//   - RTF 的 {\rtf；
//   - ZIP 的本地文件头，且第一个条目是 OOXML 或 OpenDocument 的（见 requestFeatureOfficeZip）。
//
// 只认 Base64：正文里直接贴一段 RTF 源码不算。反过来，正文恰好以这样一段 Base64 开头也算，
// 分不出它是附件还是在谈论附件。
//
// partial 表示 value 只是字符串开头的一小段，后面还有没给进来的内容：这时只在后面是什么都
// 不影响结论时才下结论，否则返回 requestFeaturePayloadUnknown。
func requestFeatureSniffPayload(value []byte, partial bool) requestFeaturePayloadVerdict {
	unknown := requestFeaturePayloadOther
	if partial {
		unknown = requestFeaturePayloadUnknown
	}
	value = bytes.TrimLeft(value, " \t\r\n")
	scheme := requestFeatureDataURLScheme
	if len(value) < len(scheme) {
		if requestFeatureEqualFold(value, scheme[:len(value)]) {
			// 全是空白，或者 data: 还没写完。
			return unknown
		}
	} else if requestFeatureEqualFold(value[:len(scheme)], scheme) {
		comma := bytes.IndexByte(value, ',')
		if comma < 0 {
			return unknown
		}
		value = value[comma+1:]
	}
	var signature [8]byte
	start, more := requestFeatureAppendBase64(signature[:0], value)
	switch {
	case bytes.Equal(start, requestFeatureOLEMagic), bytes.HasPrefix(start, requestFeatureRTFMagic):
		return requestFeaturePayloadOffice
	case bytes.HasPrefix(start, requestFeatureZipMagic):
		var buffer [requestFeatureMaxPayloadBytes]byte
		if archive, _ := requestFeatureAppendBase64(buffer[:0], value); requestFeatureOfficeZip(archive) {
			return requestFeaturePayloadOffice
		}
		return unknown
	case more && (bytes.HasPrefix(requestFeatureOLEMagic, start) || bytes.HasPrefix(requestFeatureRTFMagic, start) || bytes.HasPrefix(requestFeatureZipMagic, start)):
		// Base64 读到 value 的结尾还没断，已有的几个字节和某个签名的开头对得上。
		return unknown
	}
	return requestFeaturePayloadOther
}

// requestFeatureBase64Values 是 Base64 字符到它代表的 6 位值的对照，标准与 URL 安全两套字符集
// 都在里面。空白记成 requestFeatureBase64Space，其余不属于 Base64 的字节（含补位的等号）
// 记成 requestFeatureBase64Stop。
var requestFeatureBase64Values = func() (values [256]byte) {
	for c := range values {
		values[c] = requestFeatureBase64Stop
	}
	for value, c := range []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789") {
		values[c] = byte(value)
	}
	values['+'], values['-'] = 62, 62
	values['/'], values['_'] = 63, 63
	for _, c := range []byte(" \t\r\n") {
		values[c] = requestFeatureBase64Space
	}
	return values
}()

const (
	requestFeatureBase64Space = 0xFE
	requestFeatureBase64Stop  = 0xFF
)

// requestFeatureAppendBase64 把 text 开头的 Base64 解到 dst 后面，直到 dst 的容量用完、text
// 读完，或碰到不属于 Base64 的字符（含补位的等号）。标准与 URL 安全两套字符集都认，空白
// 跳过，不要求补齐；最后不足四个字符的一组能解出几个字节就解几个。more 报告是不是因为
// text 读完才停下的：text 后面要是还有内容，还能接着解。
func requestFeatureAppendBase64(dst, text []byte) (decoded []byte, more bool) {
	var bits uint32
	count := 0
	for _, c := range text {
		if len(dst) == cap(dst) {
			return dst, false
		}
		sextet := requestFeatureBase64Values[c]
		if sextet == requestFeatureBase64Space {
			continue
		}
		if sextet == requestFeatureBase64Stop {
			return requestFeatureAppendBase64Group(dst, bits, count), false
		}
		bits = bits<<6 | uint32(sextet)
		if count++; count == 4 {
			dst = requestFeatureAppendBase64Group(dst, bits, count)
			bits, count = 0, 0
		}
	}
	dst = requestFeatureAppendBase64Group(dst, bits, count)
	return dst, len(dst) < cap(dst)
}

// requestFeatureAppendBase64Group 把攒下的 count 个字符（每个 6 位，在 bits 的低位）解成字节，
// 接到 dst 后面，不超过 dst 的容量。
func requestFeatureAppendBase64Group(dst []byte, bits uint32, count int) []byte {
	// 2、3、4 个字符分别是 1、2、3 个字节；落单的 1 个字符凑不出一个字节。
	bits <<= uint(6 * (4 - count))
	for n := 0; n < count-1 && len(dst) < cap(dst); n++ {
		dst = append(dst, byte(bits>>uint(16-8*n)))
	}
	return dst
}

// requestFeatureOfficeZip 判断一段 ZIP 的开头是不是 OOXML 或 OpenDocument：看第一个本地
// 文件头里的条目名。OOXML 的第一个条目是 [Content_Types].xml，或在 _rels/、docProps/、
// word/、xl/、ppt/、customXml/ 之下（各家写文件的库顺序不一样）；OpenDocument 的第一个
// 条目是不压缩的 mimetype，内容以 application/vnd.oasis.opendocument 开头。普通压缩包、
// jar、apk、epub 的第一个条目都不是这些。archive 不完整时只看已有的部分。
func requestFeatureOfficeZip(archive []byte) bool {
	if len(archive) < requestFeatureZipHeaderBytes {
		return false
	}
	nameLength := int(archive[26]) | int(archive[27])<<8
	extraLength := int(archive[28]) | int(archive[29])<<8
	name := archive[requestFeatureZipHeaderBytes:]
	whole := len(name) >= nameLength
	if whole {
		name = name[:nameLength]
	}
	if whole && requestFeatureEqualFold(name, requestFeatureOPCContentTypes) {
		return true
	}
	for _, directory := range requestFeatureOPCDirectories {
		if len(name) >= len(directory) && requestFeatureEqualFold(name[:len(directory)], directory) {
			return true
		}
	}
	if whole && bytes.Equal(name, requestFeatureODFMimetypeEntry) {
		content := requestFeatureZipHeaderBytes + nameLength + extraLength
		if family := requestFeatureODFMediaTypeFamily; len(archive) >= content+len(family) {
			return bytes.Equal(archive[content:content+len(family)], family)
		}
	}
	return false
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
