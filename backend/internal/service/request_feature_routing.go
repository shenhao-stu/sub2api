package service

import (
	"bytes"
	"context"
	"slices"
	"strings"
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

// DetectRequestFeatures 从请求体识别选号需要知道的特征。只读扫描，不解析 JSON，
// 对 Gemini 原生、Chat Completions、Responses、Messages 四种请求体通用。
func DetectRequestFeatures(body []byte) []string {
	if requestBodyCarriesOfficeDocument(body) {
		return []string{RequestFeatureOfficeDocument}
	}
	return nil
}

var (
	requestFeatureMIMEAnchor = []byte("application/")
	// 紧跟 application/ 的 Office 子类型；exact 为 true 时子类型必须到此结束。
	requestFeatureOfficeSubtypes = []struct {
		prefix []byte
		exact  bool
	}{
		{[]byte("vnd.openxmlformats-officedocument."), false},
		{[]byte("vnd.oasis.opendocument."), false},
		{[]byte("vnd.ms-excel"), false},
		{[]byte("vnd.ms-powerpoint"), false},
		{[]byte("vnd.ms-word"), false},
		{[]byte("msword"), true},
		{[]byte("rtf"), true},
	}
	requestFeatureDataURLPrefix = []byte(`"data:`)
	requestFeatureFilenameKey   = []byte(`"filename"`)
	requestFeatureOfficeExts    = []string{
		".docx", ".xlsx", ".pptx", ".doc", ".xls", ".ppt", ".odt", ".ods", ".odp", ".rtf",
		".docm", ".xlsm", ".pptm", ".dotx", ".xltx", ".potx", ".ppsx",
	}
)

// requestBodyCarriesOfficeDocument 报告请求体里是否有一个 JSON 字符串值正好是 Office
// 类型的 MIME（mimeType / mime_type / media_type 的值），或是以它开头的 data URL，
// 或有一个 filename 值带 Office 扩展名。正文里提到这些字样不算：正文中的引号在 JSON
// 里是转义的，MIME 之后也不会紧跟字符串结束。
func requestBodyCarriesOfficeDocument(body []byte) bool {
	for offset := 0; offset < len(body); {
		idx := bytes.Index(body[offset:], requestFeatureMIMEAnchor)
		if idx < 0 {
			break
		}
		start := offset + idx
		offset = start + len(requestFeatureMIMEAnchor)
		if !requestFeatureStringValueStartsAt(body, start) {
			continue
		}
		if requestFeatureOfficeSubtypeAt(body[offset:]) {
			return true
		}
	}
	for offset := 0; offset < len(body); {
		idx := bytes.Index(body[offset:], requestFeatureFilenameKey)
		if idx < 0 {
			break
		}
		start := offset + idx
		offset = start + len(requestFeatureFilenameKey)
		if start > 0 && body[start-1] == '\\' {
			continue
		}
		if requestFeatureOfficeFilenameValueAt(body[offset:]) {
			return true
		}
	}
	return false
}

// requestFeatureStringValueStartsAt 报告 pos 是否是一个 JSON 字符串值的开头，
// 或紧跟在该值开头的 "data:" 之后。
func requestFeatureStringValueStartsAt(body []byte, pos int) bool {
	quote := pos - 1
	if pos >= len(requestFeatureDataURLPrefix) && bytes.Equal(body[pos-len(requestFeatureDataURLPrefix):pos], requestFeatureDataURLPrefix) {
		quote = pos - len(requestFeatureDataURLPrefix)
	}
	if quote < 0 || body[quote] != '"' {
		return false
	}
	return quote == 0 || body[quote-1] != '\\'
}

func requestFeatureOfficeSubtypeAt(rest []byte) bool {
	for _, subtype := range requestFeatureOfficeSubtypes {
		if len(rest) < len(subtype.prefix) || !bytes.EqualFold(rest[:len(subtype.prefix)], subtype.prefix) {
			continue
		}
		end := len(subtype.prefix)
		if !subtype.exact {
			for end < len(rest) && requestFeatureMIMETokenByte(rest[end]) {
				end++
			}
		}
		// 值必须在 MIME 处结束：字符串闭合，或 data URL / 参数的分号。
		if end < len(rest) && (rest[end] == '"' || rest[end] == ';') {
			return true
		}
	}
	return false
}

func requestFeatureMIMETokenByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '.' || b == '-' || b == '+' || b == '_'
}

// requestFeatureOfficeFilenameValueAt 接在 "filename" 键之后，读取其字符串值并判断扩展名。
func requestFeatureOfficeFilenameValueAt(rest []byte) bool {
	i := 0
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n' || rest[i] == '\r') {
		i++
	}
	if i >= len(rest) || rest[i] != ':' {
		return false
	}
	i++
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n' || rest[i] == '\r') {
		i++
	}
	if i >= len(rest) || rest[i] != '"' {
		return false
	}
	i++
	const maxFilenameBytes = 1024
	end := i
	for end < len(rest) && end-i <= maxFilenameBytes && rest[end] != '"' {
		if rest[end] == '\\' {
			end++
		}
		end++
	}
	if end >= len(rest) || rest[end] != '"' {
		return false
	}
	name := strings.ToLower(string(rest[i:end]))
	for _, ext := range requestFeatureOfficeExts {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	return false
}
