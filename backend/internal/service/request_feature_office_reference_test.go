//go:build unit

package service

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// 参照实现：用 encoding/json 把请求体整个解出来，再按 requestBodyCarriesOfficeDocument 的
// 规则判断：附件位置上的类型、文件名和链接，加上任何位置的字符串值开头的内容嗅探。它慢、
// 要分配，只在测试里用来和顺着读的扫描器对照。类型表、扩展名表和文件开头的判断在这里另写
// 了一份，Base64 用 encoding/base64 解，不引用被测代码里的实现。

// officeRefString 是解出来的一个字符串，带着它在请求体里两个引号之间的原文。
type officeRefString struct {
	value string
	raw   []byte
}

type officeRefMember struct {
	key   string
	value any
}

// officeRefObject 保留键的顺序和重复的键。数组是 []any，其余标量照 encoding/json 的类型。
type officeRefObject []officeRefMember

// officeReferenceDecode 借 encoding/json 的词法流把请求体解成一棵树。
func officeReferenceDecode(body []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	value, err := officeReferenceDecodeValue(decoder, body)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	return value, nil
}

func officeReferenceDecodeValue(decoder *json.Decoder, body []byte) (any, error) {
	before := decoder.InputOffset()
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token := token.(type) {
	case json.Delim:
		if token == '[' {
			elements := []any{}
			for decoder.More() {
				element, err := officeReferenceDecodeValue(decoder, body)
				if err != nil {
					return nil, err
				}
				elements = append(elements, element)
			}
			_, err := decoder.Token()
			return elements, err
		}
		object := officeRefObject{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			value, err := officeReferenceDecodeValue(decoder, body)
			if err != nil {
				return nil, err
			}
			object = append(object, officeRefMember{key: key.(string), value: value})
		}
		_, err := decoder.Token()
		return object, err
	case string:
		// 上一个词法单元和这个字符串之间只有空白和一个分隔符，往后找到的第一个引号就是开头。
		start := int(before) + bytes.IndexByte(body[before:], '"')
		return officeRefString{value: token, raw: body[start+1 : decoder.InputOffset()-1]}, nil
	default:
		return token, nil
	}
}

type officeRefNode int

const (
	officeRefRoot officeRefNode = iota
	officeRefPart
	officeRefAttachment
	officeRefFunctionResponse
	officeRefPrompt
	officeRefPromptVariables
)

// officeReference 按规则走一遍解出来的树。扫描器对键名、类型、文件名和链接各自只读开头
// 一段原文；参照实现看的是整个值，所以碰到原文超过上限、两边可能因此得出不同结论的值时
// 把 beyondLimits 置位，这样的请求体不拿来对照。
type officeReference struct {
	beyondLimits bool
	// 看过的链接一共有多少个参数。
	linkParameters int
}

// officeReferenceVerdict 返回参照实现的结论。comparable 为 false 表示请求体不是合法 JSON，
// 或者结论取决于扫描器的长度上限。
func officeReferenceVerdict(body []byte) (carries, comparable bool) {
	// encoding/json 不接受 BOM；扫描器跳过请求体最前面的一个。
	body = bytes.TrimPrefix(body, []byte("\uFEFF"))
	if !json.Valid(body) {
		return false, false
	}
	root, err := officeReferenceDecode(body)
	if err != nil {
		return false, false
	}
	var reference officeReference
	object, ok := root.(officeRefObject)
	if !ok {
		return false, true
	}
	structure := reference.object(object, 0, officeRefRoot)
	payload := reference.payloadAnywhere(object)
	return structure || payload, !reference.beyondLimits
}

// payloadAnywhere 报告树里有没有哪个字符串值的开头是 Office 文档的 Base64。键不看；位置、
// 嵌套多深都不管。
func (r *officeReference) payloadAnywhere(value any) bool {
	found := false
	switch value := value.(type) {
	case officeRefString:
		return r.payload(value)
	case []any:
		for _, element := range value {
			found = r.payloadAnywhere(element) || found
		}
	case officeRefObject:
		for _, member := range value {
			found = r.payloadAnywhere(member.value) || found
		}
	}
	return found
}

// payload 判断一个字符串值。扫描器只读原文开头的 requestFeatureMaxPayloadHeadBytes 字节：
// 一个字节的内容最多要 6 个字节的原文（\uXXXX），所以解出来的前 sure 个字节它一定读到了。
// 整个值算 Office 文档、只看这前 sure 个字节却认不出来时，结论取决于那个上限，不拿来对照。
func (r *officeReference) payload(text officeRefString) bool {
	whole := officeRefIsPayload(text.value)
	const sure = (requestFeatureMaxPayloadHeadBytes - 12) / 6
	if whole && len(text.raw) > requestFeatureMaxPayloadHeadBytes && !officeRefIsPayload(text.value[:min(len(text.value), sure)]) {
		r.beyondLimits = true
	}
	return whole
}

// officeRefIsPayload 判断一个解出来的字符串开头是不是 Office 文档的 Base64：前面可以有空白，
// 可以有 data URL 的头（第一个逗号之前的部分，写的什么类型都不看）。
func officeRefIsPayload(value string) bool {
	value = strings.TrimLeft(value, " \t\r\n")
	if len(value) >= len("data:") && officeRefLower(value[:len("data:")]) == "data:" {
		_, data, found := strings.Cut(value, ",")
		if !found {
			return false
		}
		value = data
	}
	content := officeRefBase64Start(value)
	switch {
	case bytes.HasPrefix(content, []byte("\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1")):
		return true // OLE 复合文件
	case bytes.HasPrefix(content, []byte(`{\rtf`)):
		return true
	case bytes.HasPrefix(content, []byte("PK\x03\x04")):
		return officeRefIsOfficeZip(content)
	}
	return false
}

// officeRefBase64Start 用 encoding/base64 解出 value 开头那段 Base64 的前 512 个字节。空白
// 去掉，URL 安全的字符换成标准的，碰到别的字符（含等号）就算 Base64 到头了。
func officeRefBase64Start(value string) []byte {
	const limit = 512
	var text strings.Builder
scan:
	for i := 0; i < len(value) && text.Len() < limit*4/3+8; i++ {
		switch c := value[i]; {
		case c == ' ', c == '\t', c == '\r', c == '\n':
		case c == '-':
			text.WriteByte('+')
		case c == '_':
			text.WriteByte('/')
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
			text.WriteByte(c)
		default:
			break scan
		}
	}
	encoded := text.String()
	if len(encoded)%4 == 1 {
		// 落单的一个字符凑不出一个字节。
		encoded = encoded[:len(encoded)-1]
	}
	content, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		panic(err)
	}
	return content[:min(len(content), limit)]
}

// officeRefIsOfficeZip 看 ZIP 第一个本地文件头里的条目：OOXML 的包，或 OpenDocument 的
// mimetype。content 可能只是文件的开头一段。
func officeRefIsOfficeZip(content []byte) bool {
	const header = 30
	if len(content) < header {
		return false
	}
	nameLength := int(binary.LittleEndian.Uint16(content[26:28]))
	extraLength := int(binary.LittleEndian.Uint16(content[28:30]))
	rest := content[header:]
	complete := len(rest) >= nameLength
	name := string(rest[:min(len(rest), nameLength)])
	lower := officeRefLower(name)
	if complete && lower == "[content_types].xml" {
		return true
	}
	for _, directory := range []string{"_rels/", "docprops/", "word/", "xl/", "ppt/", "customxml/"} {
		if strings.HasPrefix(lower, directory) {
			return true
		}
	}
	if complete && name == "mimetype" && len(rest) >= nameLength+extraLength {
		return bytes.HasPrefix(rest[nameLength+extraLength:], []byte("application/vnd.oasis.opendocument"))
	}
	return false
}

func (r *officeReference) list(value any, depth int, node officeRefNode) bool {
	if depth >= 32 {
		return false
	}
	switch value := value.(type) {
	case officeRefObject:
		return r.object(value, depth+1, node)
	case []any:
		for _, element := range value {
			if object, ok := element.(officeRefObject); ok && r.object(object, depth+1, node) {
				return true
			}
		}
	}
	return false
}

func (r *officeReference) object(object officeRefObject, depth int, node officeRefNode) bool {
	var attachment, named, dataURL, plainText bool
	for _, member := range object {
		text, isText := member.value.(officeRefString)
		_, isObject := member.value.(officeRefObject)
		// 键名不分 ASCII 字母的大小写，这里统一成小写再比。
		key := officeRefLower(member.key)
		found := false
		switch node {
		case officeRefRoot:
			switch key {
			case "contents", "messages", "input", "content", "systeminstruction", "system_instruction":
				found = r.list(member.value, depth, officeRefPart)
			case "request", "requests", "generatecontentrequest", "generate_content_request":
				found = r.list(member.value, depth, officeRefRoot)
			case "prompt":
				// Responses 的提示词模板。它是对象时才有 variables。
				found = isObject && r.list(member.value, depth, officeRefPrompt)
			}

		case officeRefFunctionResponse:
			if key == "parts" {
				found = r.list(member.value, depth, officeRefPart)
			}

		case officeRefPrompt:
			if key == "variables" {
				found = isObject && r.list(member.value, depth, officeRefPromptVariables)
			}

		case officeRefPromptVariables:
			// 变量叫什么都行，值是一个内容块。
			found = r.list(member.value, depth, officeRefPart)

		case officeRefPart:
			switch key {
			case "parts", "content", "output":
				found = r.list(member.value, depth, officeRefPart)
			case "functionresponse", "function_response":
				found = isObject && r.list(member.value, depth, officeRefFunctionResponse)
			case "inlinedata", "inline_data", "filedata", "file", "input_file", "source":
				if isObject {
					attachment = true
					found = r.list(member.value, depth, officeRefAttachment)
				}
			case "file_data":
				attachment = true
				if isObject {
					found = r.list(member.value, depth, officeRefAttachment)
				} else {
					found = isText && r.dataURL(text)
				}
			case "image_url", "file_url":
				attachment = true
				if isObject {
					found = r.list(member.value, depth, officeRefAttachment)
				} else {
					found = isText && r.link(text)
				}
			case "file_id":
				attachment = true
			case "type":
				if isText && (text.value == "file" || text.value == "input_file" || text.value == "document") {
					attachment = true
				}
			case "mimetype", "mime_type", "media_type":
				found = isText && r.mediaType(text)
			case "filename", "file_name", "displayname", "display_name":
				found = isText && r.fileName(text)
			case "name", "title":
				if isText && r.fileName(text) {
					named = true
				}
			}

		case officeRefAttachment:
			switch key {
			case "mimetype", "mime_type", "media_type", "format":
				found = isText && r.mediaType(text)
			case "filename", "file_name", "displayname", "display_name", "name":
				found = isText && r.fileName(text)
			case "url", "file_url", "fileuri", "file_uri":
				found = isText && r.link(text)
			case "data", "file_data":
				if isText && r.dataURL(text) {
					dataURL = true
				}
			case "type":
				if isText && text.value == "text" {
					plainText = true
				}
			case "content":
				found = r.list(member.value, depth, officeRefPart)
			}
		}
		if found {
			return true
		}
	}
	switch node {
	case officeRefPart:
		return named && attachment
	case officeRefAttachment:
		return dataURL && !plainText
	}
	return false
}

var (
	officeRefMediaTypes = map[string]bool{
		"application/msword": true, "application/vnd.ms-excel": true, "application/vnd.ms-powerpoint": true,
		"application/rtf": true, "text/rtf": true,
		"application/x-msword": true, "application/vnd.ms-word": true, "application/msword-template": true,
		"application/msexcel": true, "application/x-msexcel": true,
		"application/powerpoint": true, "application/mspowerpoint": true, "application/x-mspowerpoint": true,
		"application/x-rtf": true, "text/richtext": true, "application/excel": true, "application/x-excel": true,
		"application/doc": true, "application/vnd.ms-office": true, "application/x-tika-msoffice": true,
		"application/x-tika-ooxml": true, "application/x-ole-storage": true,
	}
	officeRefMediaTypeFamilies = []string{
		"application/vnd.openxmlformats-officedocument.",
		"application/vnd.oasis.opendocument.",
		"application/x-vnd.oasis.opendocument.",
		"application/vnd.ms-excel.",
		"application/vnd.ms-powerpoint.",
		"application/vnd.ms-word.",
		"application/wps-office.",
	}
	officeRefSubtypeRest = regexp.MustCompile(`^[a-z0-9.+_-]+$`)
	officeRefExtensions  = map[string]bool{
		".doc": true, ".docx": true, ".docm": true, ".dotx": true, ".dotm": true,
		".xls": true, ".xlsx": true, ".xlsm": true, ".xlsb": true, ".xlt": true, ".xltx": true, ".xltm": true,
		".ppt": true, ".pptx": true, ".pptm": true, ".pps": true, ".ppsx": true, ".ppsm": true, ".potx": true, ".potm": true,
		".odt": true, ".ods": true, ".odp": true, ".ott": true, ".ots": true, ".otp": true,
		".rtf": true,
		".xla": true, ".xlam": true, ".ppam": true, ".sldx": true, ".sldm": true,
		".fodt": true, ".fods": true, ".fodp": true, ".wps": true, ".et": true, ".dps": true,
	}
	officeRefPercentEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)
	// 链接开头的 scheme://authority 或 //authority，前面可以有空白。authority 到下一个斜杠为止。
	officeRefSeparator = regexp.MustCompile(`[?&;]|%(?:25)*(?:26|3[BbFf])`)
	officeRefAuthority = regexp.MustCompile(`^[ \t\r\n]*(?:[A-Za-z][A-Za-z0-9+.-]*:)?//[^/]*`)
)

// officeRefLower 只把 ASCII 字母变成小写：MIME 和扩展名里不分大小写的只有它们。
func officeRefLower(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, value)
}

func officeRefIsMediaType(value string) bool {
	value, _, _ = strings.Cut(value, ";")
	value = officeRefLower(strings.TrimSpace(value))
	if officeRefMediaTypes[value] {
		return true
	}
	for _, family := range officeRefMediaTypeFamilies {
		if rest, ok := strings.CutPrefix(value, family); ok {
			return officeRefSubtypeRest.MatchString(rest)
		}
	}
	return false
}

// officeRefLooksLikeDataURL 报告 value 去掉开头的空白后是否以 data: 开头。
func officeRefLooksLikeDataURL(value string) bool {
	value = strings.TrimLeft(value, " \t\r\n")
	return len(value) >= len("data:") && officeRefLower(value[:len("data:")]) == "data:"
}

// officeRefDataURLType 取出 data URL 里的类型；value 不是 data URL，或类型后面没有分隔符时
// ok 为 false。
func officeRefDataURLType(value string) (mediaType string, ok bool) {
	if !officeRefLooksLikeDataURL(value) {
		return "", false
	}
	value = strings.TrimLeft(value, " \t\r\n")[len("data:"):]
	end := strings.IndexAny(value, ";,")
	if end < 0 {
		return "", false
	}
	return value[:end], true
}

// officeRefIsFileName 报告 name 的扩展名是否在表里。两头的空白和引号、结尾的点不算名字的
// 一部分。
func officeRefIsFileName(name string) bool {
	padding := func(r rune) bool { return unicode.IsSpace(r) || r == '"' || r == '\'' }
	name = strings.TrimLeftFunc(name, padding)
	name = strings.TrimRightFunc(name, func(r rune) bool { return padding(r) || r == '.' })
	dot := strings.LastIndex(name, ".")
	return dot >= 0 && officeRefExtensions[officeRefLower(name[dot:])]
}

// officeRefPercentDecode 把 %XX 换成对应的字节，写得不对的 % 原样留着。
func officeRefPercentDecode(text string) string {
	return officeRefPercentEscape.ReplaceAllStringFunc(text, func(escape string) string {
		value, _ := strconv.ParseUint(escape[1:], 16, 8)
		return string([]byte{byte(value)})
	})
}

// officeRefHasAuthority 报告链接是不是以主机名开头的（https://host、//host）。
func officeRefHasAuthority(link string) bool {
	return officeRefAuthority.MatchString(link)
}

// officeRefLinkNames 取链接路径里可能的文件名：主机名不是路径，先去掉（file:// 和
// attachment:// 后面没有斜杠时，那一段是文件名，不去掉）；结尾的斜杠不算；最后一段的整段
// 和分号之前的部分各算一个，解掉百分号编码。path 是链接里 ? 和 # 之前的部分。
func officeRefLinkNames(path string) []string {
	host := officeRefAuthority.FindString(path)
	scheme := officeRefLower(strings.TrimLeft(host, " \t\r\n"))
	hostless := strings.HasPrefix(scheme, "file://") || strings.HasPrefix(scheme, "attachment://")
	if !hostless || len(host) < len(path) {
		path = strings.TrimPrefix(path, host)
	}
	path = strings.TrimRight(path, "/")
	segment := path[strings.LastIndex(path, "/")+1:]
	before, _, _ := strings.Cut(segment, ";")
	return []string{officeRefPercentDecode(segment), officeRefPercentDecode(before)}
}

func (r *officeReference) mediaType(text officeRefString) bool {
	if len(text.raw) > requestFeatureMaxMediaTypeBytes {
		r.beyondLimits = true
	}
	return officeRefIsMediaType(text.value)
}

func (r *officeReference) fileName(text officeRefString) bool {
	if len(text.raw) > requestFeatureMaxNameBytes {
		r.beyondLimits = true
	}
	return officeRefIsFileName(text.value)
}

// officeRefTypeWithinLimit 报告 data URL 的类型是否写在原文的前 limit 字节里。类型后面的
// 分隔符落在这一段里，扫描器读到的类型就是完整的，后面的数据多长都不影响结论。
func officeRefTypeWithinLimit(text officeRefString, limit int) bool {
	return len(text.raw) <= limit || bytes.ContainsAny(text.raw[:limit], ";,")
}

func (r *officeReference) dataURL(text officeRefString) bool {
	if !officeRefLooksLikeDataURL(text.value) {
		// 裸 Base64 之类，多长都不是 data URL。
		return false
	}
	if !officeRefTypeWithinLimit(text, requestFeatureMaxMediaTypeBytes) {
		r.beyondLimits = true
	}
	mediaType, ok := officeRefDataURLType(text.value)
	return ok && officeRefIsMediaType(mediaType)
}

func (r *officeReference) link(text officeRefString) bool {
	value := text.value
	if officeRefLooksLikeDataURL(value) {
		if !officeRefTypeWithinLimit(text, requestFeatureMaxNameBytes) {
			r.beyondLimits = true
		}
		if mediaType, ok := officeRefDataURLType(value); ok {
			return officeRefIsMediaType(mediaType)
		}
	}
	if len(text.raw) > requestFeatureMaxNameBytes {
		r.beyondLimits = true
	}
	if r.linkParameters += officeRefParameters(value); r.linkParameters > requestFeatureMaxLinkParameters {
		r.beyondLimits = true
	}
	return officeRefIsLink(value, 0)
}

// officeRefParameters 返回一个链接连同套着的链接最多算多少个参数：数参数的分隔符，写成百分号
// 编码的（套几层都行）也算；再加上按长度折算的，链接里的每个字节在每一层最多算一次。
func officeRefParameters(link string) int {
	return 3 + len(officeRefSeparator.FindAllString(link, -1)) + 4*(len(link)/64+1)
}

// officeRefIsLink 报告一个链接里有没有 Office 的文件名。片段不看。文件名在路径的最后一段
// 里，或者在查询串某个参数的值里：值本身可以是文件名（它不是以主机名开头的链接时，问号之前
// 的部分），也可以是另一个链接，最多套三层。
func officeRefIsLink(link string, depth int) bool {
	link, _, _ = strings.Cut(link, "#")
	path, query, _ := strings.Cut(link, "?")
	for _, name := range officeRefLinkNames(path) {
		if officeRefIsFileName(name) {
			return true
		}
	}
	if depth >= 3 {
		return false
	}
	for _, parameter := range strings.FieldsFunc(query, func(r rune) bool { return r == '&' || r == ';' }) {
		if _, assigned, ok := strings.Cut(parameter, "="); ok {
			parameter = assigned
		}
		parameter = officeRefPercentDecode(strings.ReplaceAll(parameter, "+", " "))
		if !officeRefHasAuthority(parameter) {
			if name, _, _ := strings.Cut(parameter, "?"); officeRefIsFileName(name) {
				return true
			}
		}
		if officeRefIsLink(parameter, depth+1) {
			return true
		}
	}
	return false
}
