//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

// 参照实现：用 encoding/json 把请求体整个解出来，再按 requestBodyCarriesOfficeDocument 的
// 结构规则判断。它慢、要分配，只在测试里用来和顺着读的扫描器对照。类型表与扩展名表在这里
// 另写了一份，不引用被测代码里的表。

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
)

// officeReference 按规则走一遍解出来的树。扫描器对键名、类型、文件名和链接各自只读开头
// 一段原文；参照实现看的是整个值，所以碰到原文超过上限、两边可能因此得出不同结论的值时
// 把 beyondLimits 置位，这样的请求体不拿来对照。
type officeReference struct {
	beyondLimits bool
}

// officeReferenceVerdict 返回参照实现的结论。comparable 为 false 表示请求体不是合法 JSON，
// 或者结论取决于扫描器的长度上限。
func officeReferenceVerdict(body []byte) (carries, comparable bool) {
	if !json.Valid(body) {
		return false, false
	}
	root, err := officeReferenceDecode(body)
	if err != nil {
		return false, false
	}
	var reference officeReference
	object, ok := root.(officeRefObject)
	carries = ok && reference.object(object, 0, officeRefRoot)
	return carries, !reference.beyondLimits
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
		found := false
		switch node {
		case officeRefRoot:
			switch member.key {
			case "contents", "messages", "input", "content", "systemInstruction", "system_instruction":
				found = r.list(member.value, depth, officeRefPart)
			case "request", "requests", "generateContentRequest", "generate_content_request":
				found = r.list(member.value, depth, officeRefRoot)
			}

		case officeRefFunctionResponse:
			if member.key == "parts" {
				found = r.list(member.value, depth, officeRefPart)
			}

		case officeRefPart:
			switch member.key {
			case "parts", "content", "output":
				found = r.list(member.value, depth, officeRefPart)
			case "functionResponse", "function_response":
				found = isObject && r.list(member.value, depth, officeRefFunctionResponse)
			case "inlineData", "inline_data", "fileData", "file", "input_file", "source":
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
			case "mimeType", "mime_type", "media_type":
				found = isText && r.mediaType(text)
			case "filename", "file_name", "displayName", "display_name":
				found = isText && r.fileName(text)
			case "name":
				if isText && r.fileName(text) {
					named = true
				}
			}

		case officeRefAttachment:
			switch member.key {
			case "mimeType", "mime_type", "media_type":
				found = isText && r.mediaType(text)
			case "filename", "file_name", "displayName", "display_name", "name":
				found = isText && r.fileName(text)
			case "url", "file_url", "fileUri", "file_uri":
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
	}
	officeRefMediaTypeFamilies = []string{
		"application/vnd.openxmlformats-officedocument.",
		"application/vnd.oasis.opendocument.",
		"application/x-vnd.oasis.opendocument.",
		"application/vnd.ms-excel.",
		"application/vnd.ms-powerpoint.",
		"application/vnd.ms-word.",
	}
	officeRefSubtypeRest = regexp.MustCompile(`^[a-z0-9.+_-]+$`)
	officeRefExtensions  = map[string]bool{
		".doc": true, ".docx": true, ".docm": true, ".dotx": true, ".dotm": true,
		".xls": true, ".xlsx": true, ".xlsm": true, ".xlsb": true, ".xlt": true, ".xltx": true, ".xltm": true,
		".ppt": true, ".pptx": true, ".pptm": true, ".pps": true, ".ppsx": true, ".ppsm": true, ".potx": true, ".potm": true,
		".odt": true, ".ods": true, ".odp": true, ".ott": true, ".ots": true, ".otp": true,
		".rtf": true,
	}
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

func officeRefIsFileName(name string) bool {
	name = strings.TrimSpace(name)
	dot := strings.LastIndex(name, ".")
	return dot >= 0 && officeRefExtensions[officeRefLower(name[dot:])]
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
	value, _, _ = strings.Cut(value, "#")
	path, _, hasQuery := strings.Cut(value, "?")
	segment := path[strings.LastIndex(path, "/")+1:]
	if strings.Contains(segment, ".") {
		return officeRefIsFileName(segment)
	}
	return hasQuery && officeRefIsFileName(value)
}
