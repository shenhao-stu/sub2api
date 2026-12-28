//go:build unit

package service

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// 内容嗅探的测试：附件写的类型和名字都看不出是 Office 文档时，按数据的开头认。
// 用到的二进制文件都在这里现做，不读文件。

// officePayloadFixture 是一份文件的内容，以及它算不算 Office 文档。
type officePayloadFixture struct {
	name    string
	content []byte
	// 认出它是 Office 文档至少要读到的字节数；不算 Office 文档的为 0。
	needs int
}

func (f officePayloadFixture) office() bool { return f.needs > 0 }

type officeZipEntry struct {
	name    string
	content string
	stored  bool // 不压缩
}

func officeTestZip(entries ...officeZipEntry) []byte {
	var out bytes.Buffer
	writer := zip.NewWriter(&out)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		if entry.stored {
			header.Method = zip.Store
		}
		file, err := writer.CreateHeader(header)
		if err == nil {
			_, err = file.Write([]byte(entry.content))
		}
		if err != nil {
			panic(err)
		}
	}
	if err := writer.Close(); err != nil {
		panic(err)
	}
	return out.Bytes()
}

const (
	officeZipHeaderBytes = 30 // ZIP 本地文件头里条目名之前的部分
	officeODFFamily      = "application/vnd.oasis.opendocument"
)

// officeOPCZip 做一个 OOXML 包，条目按给的顺序写。
func officeOPCZip(names ...string) []byte {
	entries := make([]officeZipEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, officeZipEntry{name: name, content: `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><x/>`})
	}
	return officeTestZip(entries...)
}

func officeODFZip(mediaType string) []byte {
	return officeTestZip(
		officeZipEntry{name: "mimetype", content: mediaType, stored: true},
		officeZipEntry{name: "content.xml", content: `<?xml version="1.0" encoding="UTF-8"?><office:document-content/>`},
		officeZipEntry{name: "META-INF/manifest.xml", content: `<?xml version="1.0" encoding="UTF-8"?><manifest:manifest/>`},
	)
}

var officePayloadFixtures = sync.OnceValue(func() []officePayloadFixture {
	// OLE 复合文件头：签名之后是 CLSID、版本、字节序、扇区大小，一共 512 字节。
	ole := append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, make([]byte, 504)...)
	copy(ole[24:], []byte{0x3E, 0x00, 0x03, 0x00, 0xFE, 0xFF, 0x09, 0x00, 0x06, 0x00})

	// 同一个 docx，把本地文件头里的时间、校验和、长度换成 0xFB 0xEF 0xBE 0xFF 这样的字节：
	// 它们写成标准 Base64 带 + 和 /，写成 URL 安全的带 - 和 _。
	docx := officeOPCZip("[Content_Types].xml", "_rels/.rels", "word/document.xml")
	odd := bytes.Clone(docx)
	for i := 10; i < 26; i++ {
		odd[i] = []byte{0xFB, 0xEF, 0xBE, 0xFF}[i%4]
	}

	opc := func(marker string) int { return officeZipHeaderBytes + len(marker) }
	odf := officeZipHeaderBytes + len("mimetype") + len(officeODFFamily)
	fixtures := []officePayloadFixture{
		{"ole compound file", ole, 8},
		{"rtf", []byte(`{\rtf1\ansi\ansicpg1252\deff0{\fonttbl{\f0\fnil Calibri;}}\pard Quarterly report\par}`), len(`{\rtf`)},
		{"docx", docx, opc("[Content_Types].xml")},
		{"docx with odd header bytes", odd, opc("[Content_Types].xml")},
		// openpyxl 先写 docProps，[Content_Types].xml 在最后。
		{"xlsx written by openpyxl", officeOPCZip("docProps/app.xml", "docProps/core.xml", "xl/theme/theme1.xml", "xl/worksheets/sheet1.xml", "xl/styles.xml", "_rels/.rels", "xl/workbook.xml", "xl/_rels/workbook.xml.rels", "[Content_Types].xml"), opc("docProps/")},
		{"docx starting with _rels", officeOPCZip("_rels/.rels", "word/document.xml", "[Content_Types].xml"), opc("_rels/")},
		{"docx starting with word", officeOPCZip("word/document.xml", "[Content_Types].xml"), opc("word/")},
		{"xlsx starting with xl", officeOPCZip("xl/workbook.xml", "[Content_Types].xml"), opc("xl/")},
		{"pptx starting with ppt", officeOPCZip("ppt/presentation.xml", "[Content_Types].xml"), opc("ppt/")},
		{"docx starting with customXml", officeOPCZip("customXml/item1.xml", "[Content_Types].xml"), opc("customXml/")},
		{"odt", officeODFZip("application/vnd.oasis.opendocument.text"), odf},
		{"ods", officeODFZip("application/vnd.oasis.opendocument.spreadsheet"), odf},
		{"odp template", officeODFZip("application/vnd.oasis.opendocument.presentation-template"), odf},

		{"plain zip", officeTestZip(officeZipEntry{name: "readme.txt", content: "hello"}, officeZipEntry{name: "word/document.xml", content: "<x/>"}), 0},
		{"zip of a folder named like the package parts", officeTestZip(officeZipEntry{name: "wordlist/en.txt", content: "a\nb\n"}, officeZipEntry{name: "xlsx/a.txt", content: "a"}), 0},
		{"jar", officeTestZip(officeZipEntry{name: "META-INF/MANIFEST.MF", content: "Manifest-Version: 1.0\r\n"}, officeZipEntry{name: "com/example/Main.class", content: "\xCA\xFE\xBA\xBE"}), 0},
		{"apk", officeTestZip(officeZipEntry{name: "AndroidManifest.xml", content: "\x03\x00\x08\x00"}, officeZipEntry{name: "classes.dex", content: "dex\n035\x00"}), 0},
		{"epub", officeTestZip(officeZipEntry{name: "mimetype", content: "application/epub+zip", stored: true}, officeZipEntry{name: "META-INF/container.xml", content: "<container/>"}), 0},
		{"openraster", officeTestZip(officeZipEntry{name: "mimetype", content: "image/openraster", stored: true}, officeZipEntry{name: "stack.xml", content: "<image/>"}), 0},
		{"empty zip", append([]byte("PK\x05\x06"), make([]byte, 18)...), 0},
		{"png", append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89"), make([]byte, 40)...), 0},
		{"jpeg", append([]byte("\xFF\xD8\xFF\xE0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00\xFF\xDB\x00C\x00"), make([]byte, 64)...), 0},
		{"pdf", []byte("%PDF-1.7\n%\xE2\xE3\xCF\xD3\n1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n"), 0},
		{"gzip", append([]byte("\x1F\x8B\x08\x00\x00\x00\x00\x00\x00\x03"), make([]byte, 30)...), 0},
		{"plain text", []byte("word/document.xml and [Content_Types].xml are parts of a docx; {\\rtf1 starts an RTF file."), 0},
	}
	for _, fixture := range fixtures {
		if fixture.office() && len(fixture.content) < fixture.needs {
			panic(fixture.name + " is shorter than the part that identifies it")
		}
	}
	return fixtures
})

func officePayloadFixtureNamed(name string) officePayloadFixture {
	for _, fixture := range officePayloadFixtures() {
		if fixture.name == name {
			return fixture
		}
	}
	panic("no fixture named " + name)
}

// officePayloadEncoding 把文件内容写成请求体里的一个 JSON 字符串（不含两边的引号）。
type officePayloadEncoding struct {
	name   string
	encode func(content []byte) string
}

func officeStdBase64(content []byte) string { return base64.StdEncoding.EncodeToString(content) }

// officeEscapeEvery 把 text 的前 count 个字符逐个写成 \uXXXX。
func officeEscapeEvery(text string, count int) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		if i < count {
			fmt.Fprintf(&out, `\u%04x`, text[i])
		} else {
			out.WriteByte(text[i])
		}
	}
	return out.String()
}

func officePayloadEncodings() []officePayloadEncoding {
	wrap := func(text string) string {
		var out strings.Builder
		for len(text) > 76 {
			out.WriteString(text[:76] + `\r\n`)
			text = text[76:]
		}
		return out.String() + text
	}
	return []officePayloadEncoding{
		{"bare base64", officeStdBase64},
		{"bare base64 without padding", func(content []byte) string { return base64.RawStdEncoding.EncodeToString(content) }},
		{"url-safe base64", func(content []byte) string { return base64.URLEncoding.EncodeToString(content) }},
		{"url-safe base64 without padding", func(content []byte) string { return base64.RawURLEncoding.EncodeToString(content) }},
		{"base64 wrapped at 76 columns", func(content []byte) string { return wrap(officeStdBase64(content)) }},
		{"base64 after whitespace", func(content []byte) string { return ` \n\t ` + officeStdBase64(content) }},
		{"base64 with escaped slashes", func(content []byte) string { return strings.ReplaceAll(officeStdBase64(content), "/", `\/`) }},
		{"base64 with the first character escaped", func(content []byte) string { return officeEscapeEvery(officeStdBase64(content), 1) }},
		{"base64 with the first 120 characters escaped", func(content []byte) string { return officeEscapeEvery(officeStdBase64(content), 120) }},
		{"data url without a type", func(content []byte) string { return "data:;base64," + officeStdBase64(content) }},
		{"data url with nothing but base64", func(content []byte) string { return "data:base64," + officeStdBase64(content) }},
		{"data url application/zip", func(content []byte) string { return "data:application/zip;base64," + officeStdBase64(content) }},
		{"data url application/octet-stream", func(content []byte) string {
			return "data:application/octet-stream;base64," + officeStdBase64(content)
		}},
		{"data url with a wrong type", func(content []byte) string { return "data:image/png;base64," + officeStdBase64(content) }},
		{"data url with a percent-encoded type", func(content []byte) string {
			return "data:application%2Fx-unknown;name=upload.bin;base64," + officeStdBase64(content)
		}},
		{"data url in upper case after whitespace", func(content []byte) string {
			return ` DATA:APPLICATION/OCTET-STREAM;BASE64,` + officeStdBase64(content)
		}},
		{"data url with escaped slashes", func(content []byte) string {
			return strings.ReplaceAll("data:application/octet-stream;base64,"+officeStdBase64(content), "/", `\/`)
		}},
		{"data url with url-safe base64", func(content []byte) string {
			return "data:application/octet-stream;base64," + base64.RawURLEncoding.EncodeToString(content)
		}},
		{"data url with a space after the comma", func(content []byte) string { return "data:application/zip;base64, " + officeStdBase64(content) }},
		{"data url fully escaped", func(content []byte) string {
			return officeEscapeEvery("data:application/octet-stream;base64,"+officeStdBase64(content), 200)
		}},
	}
}

// officePayloadCarrier 把一个 JSON 字符串（已经按 JSON 写好，不含引号）放进请求体里的某个位置。
// 这些位置都没有写出 Office 的类型或文件名，认得出来只能靠内容。
type officePayloadCarrier struct {
	name string
	body func(data string) string
}

func officePayloadCarriers() []officePayloadCarrier {
	deep := func(data string) string {
		return `{"input":[` + strings.Repeat(`{"content":[`, 40) + `{"type":"input_file","file_data":"` + data + `"}` + strings.Repeat(`]}`, 40) + `]}`
	}
	return []officePayloadCarrier{
		// Gemini 原生
		{"gemini inlineData application/zip", func(data string) string {
			return officeGeminiBody(`{"text":"读一下"}`, `{"inlineData":{"mimeType":"application/zip","data":"`+data+`"}}`)
		}},
		{"gemini inlineData application/octet-stream", func(data string) string {
			return officeGeminiBody(`{"inlineData":{"mimeType":"application/octet-stream","data":"` + data + `"}}`)
		}},
		{"gemini inlineData without a type", func(data string) string {
			return officeGeminiBody(`{"inlineData":{"data":"` + data + `"}}`)
		}},
		{"gemini inline_data, data first", func(data string) string {
			return officeGeminiBody(`{"inline_data":{"data":"` + data + `","mime_type":"application/x-zip-compressed"}}`)
		}},
		{"gemini functionResponse parts", func(data string) string {
			return officeGeminiBody(`{"functionResponse":{"name":"read_file","response":{"ok":true},"parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"` + data + `"}}]}}`)
		}},
		{"gemini functionResponse response", func(data string) string {
			return officeGeminiBody(`{"functionResponse":{"name":"read_file","response":{"content":"` + data + `"}}}`)
		}},
		// Chat Completions
		{"chat file file_data", func(data string) string {
			return officeChatBody(`{"type":"file","file":{"file_data":"` + data + `"}}`)
		}},
		{"chat file file_data with a neutral name", func(data string) string {
			return officeChatBody(`{"type":"file","file":{"filename":"upload.bin","file_data":"` + data + `"}}`)
		}},
		{"chat image_url object", func(data string) string {
			return officeChatBody(`{"type":"image_url","image_url":{"url":"` + data + `"}}`)
		}},
		{"chat image_url string", func(data string) string {
			return officeChatBody(`{"type":"image_url","image_url":"` + data + `"}`)
		}},
		{"chat input_audio data", func(data string) string {
			return officeChatBody(`{"type":"input_audio","input_audio":{"data":"` + data + `","format":"wav"}}`)
		}},
		{"chat tool message content", func(data string) string {
			return `{"model":"gpt-5","messages":[{"role":"tool","tool_call_id":"c1","content":"` + data + `"}]}`
		}},
		// Responses
		{"responses input_file file_data", func(data string) string {
			return officeResponsesBody(`{"type":"input_file","file_data":"` + data + `"}`)
		}},
		{"responses input_file file_data with a neutral name", func(data string) string {
			return officeResponsesBody(`{"type":"input_file","filename":"upload","file_data":"` + data + `"}`)
		}},
		{"responses input_image image_url", func(data string) string {
			return officeResponsesBody(`{"type":"input_image","image_url":"` + data + `"}`)
		}},
		{"responses tool output parts", func(data string) string {
			return `{"input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_file","file_data":"` + data + `"}]}]}`
		}},
		{"responses tool output string", func(data string) string {
			return `{"input":[{"type":"function_call_output","call_id":"c1","output":"` + data + `"}]}`
		}},
		// Messages
		{"messages document application/zip", func(data string) string {
			return officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"application/zip","data":"` + data + `"}}`)
		}},
		{"messages document application/octet-stream", func(data string) string {
			return officeMessagesBody(`{"type":"document","source":{"type":"base64","media_type":"application/octet-stream","data":"` + data + `"}}`)
		}},
		{"messages document without a type", func(data string) string {
			return officeMessagesBody(`{"type":"document","source":{"data":"` + data + `"}}`)
		}},
		{"messages image source", func(data string) string {
			return officeMessagesBody(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}`)
		}},
		{"messages tool_result document", func(data string) string {
			return officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document","source":{"type":"base64","media_type":"application/octet-stream","data":"` + data + `"}}]}`)
		}},
		{"messages plain text document", func(data string) string {
			return officeMessagesBody(`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"` + data + `"}}`)
		}},
		// 扫描器不认识的键：没列出的、拼错的、大小写不对的。
		{"attachments array on the request", func(data string) string {
			return `{"model":"gpt-5","messages":[{"role":"user","content":"读一下"}],"attachments":[{"name":"upload","content":"` + data + `"}]}`
		}},
		{"attachments array on a message", func(data string) string {
			return `{"model":"gpt-5","messages":[{"role":"user","content":"读一下","attachments":[{"id":"a1","data":"` + data + `"}]}]}`
		}},
		{"video_url", func(data string) string {
			return officeChatBody(`{"type":"video_url","video_url":{"url":"` + data + `"}}`)
		}},
		{"mcp embedded resource blob", func(data string) string {
			return officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"resource","resource":{"uri":"file:///tmp/upload","mimeType":"application/octet-stream","blob":"` + data + `"}}]}`)
		}},
		{"misspelled inlineDate", func(data string) string {
			return officeGeminiBody(`{"inlineDate":{"mimeType":"application/octet-stream","data":"` + data + `"}}`)
		}},
		{"wrong-case InlineData", func(data string) string {
			return officeGeminiBody(`{"InlineData":{"MimeType":"application/octet-stream","Data":"` + data + `"}}`)
		}},
		{"wrong-case File and File_Data", func(data string) string {
			return officeChatBody(`{"type":"file","File":{"File_Data":"` + data + `"}}`)
		}},
		{"wrong-case Messages", func(data string) string {
			return `{"model":"claude-sonnet-4-5","Messages":[{"Role":"user","Content":[{"Type":"document","Source":{"Type":"base64","Media_Type":"application/octet-stream","Data":"` + data + `"}}]}]}`
		}},
		{"string element of a content array", func(data string) string {
			return `{"model":"gpt-5","messages":[{"role":"user","content":["` + data + `"]}]}`
		}},
		{"beyond the depth limit", deep},
		{"metadata", func(data string) string {
			return `{"metadata":{"files":{"upload":["` + data + `"]}},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		}},
		{"text part", func(data string) string {
			return officeGeminiBody(`{"text":"` + data + `"}`)
		}},
	}
}

// officePayloadBodies 从上面的表里取一部分请求体，给模糊测试当种子，也拿去和参照实现对照：
// 每种文件在每个位置各一份，再加几种文件的每种写法在四种协议形态里各一份。
func officePayloadBodies() (carries, plain []string) {
	add := func(fixture officePayloadFixture, body string) {
		if fixture.office() {
			carries = append(carries, body)
		} else {
			plain = append(plain, body)
		}
	}
	carriers, encodings := officePayloadCarriers(), officePayloadEncodings()
	for _, fixture := range officePayloadFixtures() {
		data := officeStdBase64(fixture.content)
		for _, carrier := range carriers {
			add(fixture, carrier.body(data))
		}
	}
	for _, name := range []string{"ole compound file", "rtf", "docx with odd header bytes", "xlsx written by openpyxl", "odt", "jar", "epub"} {
		fixture := officePayloadFixtureNamed(name)
		for _, encoding := range encodings {
			data := encoding.encode(fixture.content)
			for _, carrier := range carriers {
				switch carrier.name {
				case "gemini inlineData application/octet-stream", "chat file file_data", "responses input_file file_data", "messages document application/zip":
					add(fixture, carrier.body(data))
				}
			}
		}
	}
	for _, group := range officePayloadMentionGroups() {
		for _, tc := range group.cases {
			plain = append(plain, tc.body)
		}
	}
	return carries, plain
}

// 每种文件 × 每个位置 × 每种写法：Office 文档都认得出，其余的都不算。
func TestDetectRequestFeatures_OfficePayloadSniff(t *testing.T) {
	carriers, encodings := officePayloadCarriers(), officePayloadEncodings()
	for _, fixture := range officePayloadFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			for _, encoding := range encodings {
				data := encoding.encode(fixture.content)
				for _, carrier := range carriers {
					body := carrier.body(data)
					features := DetectRequestFeatures([]byte(body))
					if fixture.office() {
						require.Equal(t, []string{RequestFeatureOfficeDocument}, features, "%s / %s\n%s", carrier.name, encoding.name, body)
					} else {
						require.Empty(t, features, "%s / %s\n%s", carrier.name, encoding.name, body)
					}
				}
			}
		})
	}
}

// URL 安全的写法确实用到了 - 和 _，转义的写法确实带着转义：否则上面的表等于没测这两样。
func TestOfficePayloadEncodings_ExerciseWhatTheyClaim(t *testing.T) {
	odd := officePayloadFixtureNamed("docx with odd header bytes").content
	head := base64.StdEncoding.EncodeToString(odd)[:40]
	require.Contains(t, head, "+")
	require.Contains(t, head, "/")
	urlSafe := base64.URLEncoding.EncodeToString(odd)[:40]
	require.Contains(t, urlSafe, "-")
	require.Contains(t, urlSafe, "_")
	require.NotContains(t, urlSafe, "+")
	require.NotContains(t, urlSafe, "/")

	for _, encoding := range officePayloadEncodings() {
		data := encoding.encode(odd)
		switch {
		case strings.Contains(encoding.name, "escaped"):
			require.Contains(t, data, `\`, encoding.name)
		case strings.Contains(encoding.name, "wrapped"):
			require.Contains(t, data, `\r\n`, encoding.name)
		}
	}
	for _, name := range []string{"ole compound file", "rtf", "docx", "odt"} {
		require.True(t, officePayloadFixtureNamed(name).office())
	}
	// Base64 的开头就是文档里写的那几个字符。
	require.True(t, strings.HasPrefix(officeStdBase64(officePayloadFixtureNamed("ole compound file").content), "0M8R4KGxGuE"))
	require.True(t, strings.HasPrefix(officeStdBase64(officePayloadFixtureNamed("rtf").content), "e1xydGY"))
	require.True(t, strings.HasPrefix(officeStdBase64(officePayloadFixtureNamed("docx").content), "UEsDB"))
	require.True(t, strings.HasPrefix(officeStdBase64(officePayloadFixtureNamed("jar").content), "UEsDB"))
}

// 正文只是提到这些开头，或者只贴了一小段，不算；数据不在字符串开头的也不算。
func TestDetectRequestFeatures_OfficePayloadMentions(t *testing.T) {
	for _, group := range officePayloadMentionGroups() {
		t.Run(group.name, func(t *testing.T) {
			for _, tc := range group.cases {
				require.Empty(t, DetectRequestFeatures([]byte(tc.body)), tc.body)
			}
		})
	}
}

func officePayloadMentionGroups() []officeDetectGroup {
	docx := officeStdBase64(officePayloadFixtureNamed("docx").content)
	ole := officeStdBase64(officePayloadFixtureNamed("ole compound file").content)
	rtf := string(officePayloadFixtureNamed("rtf").content)
	var groups []officeDetectGroup
	for _, mention := range []struct{ name, text string }{
		{"zip prefix then prose", `UEsDB is how every zip file starts in Base64, docx and jar files alike`},
		{"zip prefix then chinese", `UEsDBBQABgAIAAAAIQ 是 docx 的 Base64 开头，对吗`},
		{"longer zip prefix then prose", docx[:24] + ` ... 后面省略了，这是什么文件？`},
		{"zip header cut before the name", docx[:40]},
		{"ole prefix cut short", ole[:10]},
		{"rtf prefix cut short", `e1xydG`},
		{"rtf source pasted as text", strings.ReplaceAll(rtf, `\`, `\\`)},
		{"payload in the middle of a text", `文件内容是 ` + docx},
		{"payload after a label", `base64: ` + ole},
		{"payload inside quoted json", `{\"file_data\":\"` + docx + `\"}`},
		{"data url without a comma", `data:application/zip;base64 ` + docx},
		{"prose starting with data", `data: the quarterly numbers, then ` + docx[:8]},
		{"words starting like the magic", `else if the user uploads a document, 0 means none`},
		{"hex dump", `D0 CF 11 E0 A1 B1 1A E1 是 OLE 的签名，50 4B 03 04 是 ZIP 的`},
	} {
		text := mention.text
		groups = append(groups, officeDetectGroup{mention.name, []officeDetectCase{
			{"gemini text", officeGeminiBody(`{"text":"` + text + `"}`)},
			{"chat text part", officeChatBody(`{"type":"text","text":"` + text + `"}`)},
			{"chat string content", `{"model":"gpt-5","messages":[{"role":"user","content":"` + text + `"}]}`},
			{"responses input_text", officeResponsesBody(`{"type":"input_text","text":"` + text + `"}`)},
			{"responses instructions and input", `{"model":"gpt-5","instructions":"` + text + `","input":"` + text + `"}`},
			{"messages text", officeMessagesBody(`{"type":"text","text":"` + text + `"}`)},
			{"messages tool_result", officeMessagesBody(`{"type":"tool_result","tool_use_id":"t1","content":"` + text + `"}`)},
			{"messages tool_use input", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"write_file","input":{"content":"` + text + `"}}]}]}`},
			{"gemini tool declaration", `{"contents":[{"parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"upload","description":"` + text + `"}]}]}`},
		}})
	}
	// 键不是值：键名恰好是一段 Office 文档的 Base64 也不算，不管它在不在扫描器往里走的地方。
	return append(groups, officeDetectGroup{"payload as a key", []officeDetectCase{
		{"on the request", `{"` + ole + `":"x","contents":[{"parts":[{"text":"hi"}]}]}`},
		{"on a part", `{"contents":[{"parts":[{"` + docx + `":1,"text":"hi"}]}]}`},
		{"in skipped objects", `{"metadata":{"` + ole + `":{"` + docx + `":["x"]}},"contents":[{"parts":[{"text":"hi"}]}]}`},
		{"in a skipped array, space before the colon", `{"metadata":{"a":[{"` + ole + `" : null}]},"contents":[{"parts":[{"text":"hi"}]}]}`},
		{"last thing in a skipped object", `{"contents":[{"parts":[{"text":"hi"}]}],"metadata":{"a":1,"` + docx + `":0}}`},
	}})
}

// 数据不完整时不 panic，结论只取决于已有的字节够不够认出来：从 0 字节到超过读取上限，
// 按字节截和按 Base64 字符截都试。
func TestDetectRequestFeatures_OfficePayloadTruncated(t *testing.T) {
	carriers := []officePayloadCarrier{}
	for _, carrier := range officePayloadCarriers() {
		switch carrier.name {
		case "gemini inlineData application/octet-stream", "chat file file_data", "responses input_file file_data",
			"messages document application/zip", "mcp embedded resource blob":
			carriers = append(carriers, carrier)
		}
	}
	require.Len(t, carriers, 5)

	checked := 0
	for _, fixture := range officePayloadFixtures() {
		t.Run(fixture.name, func(t *testing.T) {
			content := fixture.content
			for len(content) < requestFeatureMaxPayloadBytes+64 {
				content = append(bytes.Clone(content), make([]byte, 64)...)
			}
			check := func(data string, available int) {
				want := fixture.office() && available >= fixture.needs
				for _, carrier := range carriers {
					for _, text := range []string{data, "data:application/octet-stream;base64," + data} {
						body := carrier.body(text)
						got := DetectRequestFeatures([]byte(body)) != nil
						require.Equal(t, want, got, "%d bytes of %s in %s\n%s", available, fixture.name, carrier.name, body)
						checked++
					}
				}
			}
			for n := 0; n <= requestFeatureMaxPayloadBytes+64; n++ {
				check(base64.StdEncoding.EncodeToString(content[:n]), n)
				check(base64.RawURLEncoding.EncodeToString(content[:n]), n)
			}
			whole := base64.StdEncoding.EncodeToString(content)
			for chars := 0; chars <= (requestFeatureMaxPayloadBytes+64)*4/3; chars++ {
				check(whole[:chars], chars*6/8)
			}
		})
	}
	t.Logf("%d truncated payloads", checked)
}

// ZIP 本地文件头里的长度是文件自己写的，可以是任何值。
func TestRequestFeatureOfficeZip_HeaderLengths(t *testing.T) {
	header := func(name string, nameLength, extraLength int, rest string) []byte {
		out := append([]byte("PK\x03\x04"), make([]byte, 26)...)
		out[26], out[27] = byte(nameLength), byte(nameLength>>8)
		out[28], out[29] = byte(extraLength), byte(extraLength>>8)
		return append(append(out, name...), rest...)
	}
	for _, tc := range []struct {
		name    string
		archive []byte
		want    bool
	}{
		{"content types", header("[Content_Types].xml", 19, 0, "<Types/>"), true},
		{"content types in another case", header("[content_types].XML", 19, 0, ""), true},
		{"content types with a longer name", header("[Content_Types].xml.bak", 23, 0, ""), false},
		{"content types cut by the declared length", header("[Content_Types].xml", 18, 0, ""), false},
		{"content types longer than the data", header("[Content_Types].x", 19, 0, ""), false},
		{"directory", header("word/document.xml", 17, 0, ""), true},
		{"directory in another case", header("Word/Document.xml", 17, 0, ""), true},
		{"directory with the rest of the name missing", header("word/", 17, 0, ""), true},
		{"directory cut by the declared length", header("word/document.xml", 4, 0, ""), false},
		{"directory without the slash", header("word", 4, 0, ""), false},
		{"docProps", header("docProps/app.xml", 16, 0, ""), true},
		{"name length of zero", header("", 0, 0, "word/document.xml"), false},
		{"name length far beyond the data", header("readme", 0xFFFF, 0xFFFF, ""), false},
		{"mimetype of a text document", header("mimetype", 8, 0, "application/vnd.oasis.opendocument.text"), true},
		{"mimetype after an extra field", header("mimetype", 8, 4, "\x00\x00\x00\x00application/vnd.oasis.opendocument.text"), true},
		{"mimetype with the extra field not skipped", header("mimetype", 8, 4, "application/vnd.oasis.opendocument.text"), false},
		{"mimetype with an extra field beyond the data", header("mimetype", 8, 0xFFFF, "application/vnd.oasis.opendocument.text"), false},
		{"mimetype cut short", header("mimetype", 8, 0, "application/vnd.oasis.opendocumen"), false},
		{"mimetype of an epub", header("mimetype", 8, 0, "application/epub+zip"), false},
		{"mimetype in another case", header("MIMETYPE", 8, 0, "application/vnd.oasis.opendocument.text"), false},
		{"mimetype with a longer name", header("mimetypes", 9, 0, "application/vnd.oasis.opendocument.text"), false},
		{"header only", header("", 19, 0, ""), false},
		{"shorter than a header", []byte("PK\x03\x04\x14\x00"), false},
		{"empty", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, requestFeatureOfficeZip(tc.archive))
			// 在任何位置截断都不 panic，也不会比完整的多认出东西。
			for cut := range tc.archive {
				if requestFeatureOfficeZip(tc.archive[:cut:cut]) {
					require.True(t, tc.want, "the first %d bytes", cut)
				}
			}
		})
	}
}

// 手写的 Base64 解码和 encoding/base64 对照：两套字符集、有没有补位、中间夹着空白、
// 后面跟着别的字符、输出放不下。
func TestRequestFeatureAppendBase64_MatchesEncodingBase64(t *testing.T) {
	rng := rand.New(rand.NewSource(20261229))
	encodings := []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}
	for n := 0; n < 20000; n++ {
		content := make([]byte, rng.Intn(48))
		rng.Read(content)
		text := encodings[rng.Intn(len(encodings))].EncodeToString(content)
		// 随机截掉结尾几个字符：最后一组不完整。
		text = text[:len(text)-rng.Intn(min(len(text), 3)+1)]
		// 能解出来的字节数只取决于有多少个 Base64 字符。
		significant := strings.TrimRight(text, "=")
		want := content[:min(len(content), len(significant)*6/8)]

		var spaced strings.Builder
		for i := 0; i < len(text); i++ {
			if rng.Intn(8) == 0 {
				spaced.WriteString([]string{" ", "\n", "\r\n", "\t"}[rng.Intn(4)])
			}
			spaced.WriteByte(text[i])
		}
		tail := []string{"", "", "=", "==", "!", " !", ",", "\"", "\xff", "é"}[rng.Intn(10)]
		input := []byte(spaced.String() + tail)

		for _, capacity := range []int{0, 1, 2, 3, 4, 7, 8, len(want), len(want) + 1, 64} {
			got, more := requestFeatureAppendBase64(make([]byte, 0, capacity), input)
			require.Equal(t, want[:min(len(want), capacity)], got[:len(got):len(got)], "%q into %d bytes", input, capacity)
			require.LessOrEqual(t, len(got), capacity)
			// 只有读完了输入、输出又还有地方时，后面接上别的内容才可能再解出东西来。
			stopped := strings.TrimRight(tail, " \t\r\n") != "" || strings.HasSuffix(strings.TrimRight(text, " \t\r\n"), "=")
			require.Equal(t, !stopped && len(got) < capacity, more, "%q into %d bytes", input, capacity)
		}
	}

	// 接在已有内容后面，不动前面的字节。
	got, _ := requestFeatureAppendBase64(append(make([]byte, 0, 8), 'a', 'b'), []byte("QUJDRA"))
	require.Equal(t, "abABCD", string(got))
}

// 长字符串先只看开头一小段，那只是省事：结论必须和直接看整段开头一样。
func TestRequestFeatureOfficePayloadValue_ProbeAgreesWithTheWholeHead(t *testing.T) {
	direct := func(raw []byte) bool {
		head := raw[:min(len(raw), requestFeatureMaxPayloadHeadBytes)]
		decoded, _ := requestFeatureAppendUnescaped(make([]byte, 0, len(head)), head)
		return requestFeatureSniffPayload(decoded, false) == requestFeaturePayloadOffice
	}
	rng := rand.New(rand.NewSource(20261229))
	fixtures, encodings := officePayloadFixtures(), officePayloadEncodings()
	words := []string{"data", "data:", "Data:;base64,", "e1xy", "e1xydGY", "0M8R4KGx", "0M8R4KGxGuE", "UEsDB", "UEsDBBQA", " ", `\n`, `\t`, `\u0020`,
		`\u0055`, `\u0065`, `\/`, `\"`, "x", "=", ",", ";", "base64", "explain", "Use", "0", "é", `\ud83d\ude00`, `\ud83d`, "\xff"}
	office, compared := 0, 0
	for n := 0; n < 60000; n++ {
		var raw strings.Builder
		switch rng.Intn(4) {
		case 0:
			// 开头有长短不一的空白，可能长过先看的那一小段，也可能长过整段开头。
			raw.WriteString(strings.Repeat([]string{" ", `\n`, `\u0009`}[rng.Intn(3)], rng.Intn([]int{8, 80, 700, 2100}[rng.Intn(4)])))
		case 1:
			// data URL 的头有长有短。
			raw.WriteString("data:" + strings.Repeat("x", rng.Intn([]int{8, 80, 2100}[rng.Intn(3)])) + []string{";base64,", ",", ";", ""}[rng.Intn(4)])
		}
		switch rng.Intn(3) {
		case 0:
			fixture := fixtures[rng.Intn(len(fixtures))]
			content := fixture.content[:rng.Intn(len(fixture.content)+1)]
			raw.WriteString(encodings[rng.Intn(len(encodings))].encode(content))
		case 1:
			for count := rng.Intn(12); count > 0; count-- {
				raw.WriteString(words[rng.Intn(len(words))])
			}
		default:
			for count := rng.Intn(40); count > 0; count-- {
				raw.WriteString(words[rng.Intn(len(words))])
			}
			fixture := fixtures[rng.Intn(len(fixtures))]
			raw.WriteString(officeStdBase64(fixture.content))
		}
		input := []byte(raw.String())
		for _, cut := range []int{len(input), rng.Intn(len(input) + 1)} {
			want := direct(input[:cut:cut])
			require.Equal(t, want, requestFeatureOfficePayloadValue(input[:cut:cut]), "%s", input[:cut])
			compared++
			if want {
				office++
			}
		}
	}
	t.Logf("%d strings, %d of them Office payloads", compared, office)
	require.Greater(t, office, compared/20)
	require.Greater(t, compared-office, compared/20)
}

// 内容嗅探不分配：解码用的是栈上的缓冲区。
func TestRequestFeatureOfficePayloadValue_DoesNotAllocate(t *testing.T) {
	docx := officePayloadFixtureNamed("docx").content
	inputs := [][]byte{
		[]byte(`\n\nline one\nline two \"quoted\"` + strings.Repeat(` and more text\n`, 400)),
		[]byte(`explain the \"quarterly\" numbers` + strings.Repeat(` and more text\n`, 400)),
		[]byte(` ` + strings.Repeat(`\u0020`, 300) + officeStdBase64(docx)),
		[]byte(strings.ReplaceAll("data:application/octet-stream;base64,"+officeStdBase64(docx), "/", `\/`)),
		[]byte(officeEscapeEvery(officeStdBase64(docx), 300)),
		[]byte(officeStdBase64(docx)),
		[]byte(officeStdBase64(officePayloadFixtureNamed("jar").content)),
		[]byte(`data:image\/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==`),
	}
	results := make([]bool, len(inputs))
	allocations := testing.AllocsPerRun(200, func() {
		for i, input := range inputs {
			results[i] = requestFeatureOfficePayloadValue(input)
		}
	})
	require.Zero(t, allocations)
	require.Equal(t, []bool{false, false, true, true, true, true, false, false}, results)

	// 整个识别也一样：没认出东西、键名里也没有转义时，一次分配都没有。
	body := []byte(officeMessagesBody(
		`{"type":"text","text":"`+string(inputs[0])+`"}`,
		`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"resource","resource":{"blob":"`+string(inputs[6])+`"}}]}`,
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+string(inputs[6])+`"}}`,
	))
	var features []string
	allocations = testing.AllocsPerRun(200, func() { features = DetectRequestFeatures(body) })
	require.Zero(t, allocations)
	require.Nil(t, features)
}
