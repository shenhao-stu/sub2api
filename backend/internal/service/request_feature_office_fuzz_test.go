//go:build unit

package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// DetectRequestFeatures 在每个请求的必经之路上，用的是手写的扫描器。这个文件里的测试不看
// 某个请求体该得出什么结论，而是看它在任意输入上站不站得住：
//
//   - FuzzDetectRequestFeatures：任意字节都不 panic、会返回，重复调用结论相同；请求体是合法
//     JSON 时结论还要和参照实现一致。种子是其他测试里用到的请求体及其截断。
//   - TestDetectRequestFeatures_TruncatedBodies：每个种子在每个位置截断。
//   - TestDetectRequestFeatures_MatchesReference：成千上万个随机生成的合法请求体，与
//     encoding/json 整体解码后按同样规则判断的参照实现对照。
//
// 模糊测试这样跑（-run '^$' 是为了不先跑一遍包里其余的测试）：
//
//	go test -tags unit -run '^$' -fuzz '^FuzzDetectRequestFeatures$' -fuzztime 120s ./internal/service/
//
// 发现的失败输入会写进 testdata/fuzz/FuzzDetectRequestFeatures/，之后每次 go test 都会重放。

// officeExpectedBodies 汇总其他测试里写明了结论的请求体。几张成百上千份的大表另算，见
// officeAllExpectedBodies。
func officeExpectedBodies() (carries, plain []string) {
	protocolCarries, protocolPlain := officeProtocolGroups()
	keyCarries, keyPlain := officeKeyCaseGroups()
	for _, group := range slices.Concat(officeMissedGroups(), protocolCarries, keyCarries) {
		for _, tc := range group.cases {
			carries = append(carries, tc.body)
		}
	}
	for _, group := range slices.Concat(officeMistakenGroups(), protocolPlain, keyPlain) {
		for _, tc := range group.cases {
			plain = append(plain, tc.body)
		}
	}
	for _, tc := range officeBaselineCases() {
		if tc.want {
			carries = append(carries, tc.body)
		} else {
			plain = append(plain, tc.body)
		}
	}
	officeTypes, otherTypes := officeMediaTypeCases()
	for _, shape := range officeMediaTypeShapes() {
		for _, mediaType := range officeTypes {
			carries = append(carries, shape.body(mediaType))
		}
		for _, mediaType := range otherTypes {
			plain = append(plain, shape.body(mediaType))
		}
	}
	officeNames, otherNames := officeFileNameCases()
	for _, name := range officeNames {
		carries = append(carries, officeFileNameBody(name))
	}
	for _, name := range otherNames {
		plain = append(plain, officeFileNameBody(name))
	}
	for _, tc := range officeLargeBodyCases(2048) {
		if tc.want {
			carries = append(carries, tc.body())
		} else {
			plain = append(plain, tc.body())
		}
	}
	return carries, plain
}

// officeAllExpectedBodies 是写明了结论的全部请求体：officeExpectedBodies 加上内容嗅探的表，
// 以及类型、文件名、链接放到各个位置上的表。
func officeAllExpectedBodies() (carries, plain []string) {
	carries, plain = officeExpectedBodies()
	payloadCarries, payloadPlain := officePayloadBodies()
	fieldCarries, fieldPlain := officeFieldBodies()
	return slices.Concat(carries, payloadCarries, fieldCarries), slices.Concat(plain, payloadPlain, fieldPlain)
}

// officeDetectSeedBodies 返回其他测试里用到的全部请求体，含不成 JSON 的那些。撑大请求体的
// 几种写法取 2 KiB 的版本：24 MiB 的原样拿来当种子，变异一次的开销太大。
func officeDetectSeedBodies() []string {
	carries, plain := officeExpectedBodies()
	bodies := slices.Concat(carries, plain)
	nothing, document := officeMalformedBodies()
	for _, set := range []map[string]string{nothing, document} {
		for _, name := range slices.Sorted(maps.Keys(set)) {
			bodies = append(bodies, set[name])
		}
	}
	return append(bodies, officeNestedBody(8), officeNestedBody(31), officeNestedBody(200))
}

// officeSampledSeedBodies 从那几张大表里每隔几份取一份当种子：各种文件、位置和写法都有。
// 全拿来的话，模糊测试光过一遍种子就要半分钟。
func officeSampledSeedBodies() []string {
	var seeds []string
	sample := func(every int, carries, plain []string) {
		for index, body := range slices.Concat(carries, plain) {
			if index%every == 0 {
				seeds = append(seeds, body)
			}
		}
	}
	payloadCarries, payloadPlain := officePayloadBodies()
	sample(7, payloadCarries, payloadPlain)
	fieldCarries, fieldPlain := officeFieldBodies()
	sample(5, fieldCarries, fieldPlain)
	return seeds
}

// checkOfficeDetection 检查识别在一份输入上的表现，返回它的结论。
func checkOfficeDetection(t *testing.T, input []byte) bool {
	t.Helper()
	// 容量收到和长度一样，读过了头会直接越界，而不是读到底层数组里别的内容。
	body := bytes.Clone(input)
	body = body[:len(body):len(body)]

	features := DetectRequestFeatures(body)
	if features != nil && !slices.Equal(features, []string{RequestFeatureOfficeDocument}) {
		t.Fatalf("unexpected features %q", features)
	}
	if again := DetectRequestFeatures(body); !slices.Equal(features, again) {
		t.Fatalf("the same input gave %q and then %q", features, again)
	}
	if !bytes.Equal(body, input) {
		t.Fatalf("the input was modified")
	}
	carries := features != nil

	if want, comparable := officeReferenceVerdict(body); comparable && want != carries {
		t.Fatalf("scanner says %v, reference says %v", carries, want)
	}
	return carries
}

func FuzzDetectRequestFeatures(f *testing.F) {
	rng := rand.New(rand.NewSource(20261229))
	for _, seed := range officeDetectSeedBodies() {
		f.Add([]byte(seed))
		for n := 0; n < 3 && len(seed) > 0; n++ {
			f.Add([]byte(seed[:rng.Intn(len(seed))]))
		}
	}
	for _, seed := range officeSampledSeedBodies() {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		carries := checkOfficeDetection(t, body)
		// 扫描器从头往后读，认出附件就停：截掉后面一段只会少读，不会多认出东西。
		for _, cut := range []int{len(body) - 1, len(body) / 2, len(body) / 3} {
			if cut >= 0 && cut < len(body) && !carries && DetectRequestFeatures(body[:cut:cut]) != nil {
				t.Fatalf("the first %d bytes carry a document but the whole input does not", cut)
			}
		}
	})
}

// 每个种子在每个位置截断：不 panic，重复调用结论相同，截断后不会凭空多出特征。
func TestDetectRequestFeatures_TruncatedBodies(t *testing.T) {
	rng := rand.New(rand.NewSource(20261229))
	payloadCarries, payloadPlain := officePayloadBodies()
	fieldCarries, fieldPlain := officeFieldBodies()
	seeds, prefixes := slices.Concat(officeDetectSeedBodies(), payloadCarries, payloadPlain, fieldCarries, fieldPlain), 0
	for _, seed := range seeds {
		body := []byte(seed)
		whole := DetectRequestFeatures(body) != nil
		cuts := make([]int, 0, len(body))
		if len(body) <= 4096 {
			for cut := range body {
				cuts = append(cuts, cut)
			}
		} else {
			// 很长的请求体只取两头各 2 KiB 和中间随机的 512 处。
			for cut := 0; cut < 2048; cut++ {
				cuts = append(cuts, cut, len(body)-1-cut)
			}
			for n := 0; n < 512; n++ {
				cuts = append(cuts, rng.Intn(len(body)))
			}
		}
		for _, cut := range cuts {
			prefix := body[:cut:cut]
			carries := DetectRequestFeatures(prefix) != nil
			require.Equal(t, carries, DetectRequestFeatures(prefix) != nil, "%d bytes of %s", cut, seed)
			if carries {
				require.True(t, whole, "the first %d bytes carry a document but the whole body does not: %s", cut, seed)
			}
			prefixes++
		}
	}
	t.Logf("%d bodies, %d truncated prefixes", len(seeds), prefixes)
	require.Greater(t, len(seeds), 400)
}

// 参照实现自己先要对：其他测试里写明了结论的请求体，它得出的结论必须和写明的一样。
func TestOfficeReference_AgreesWithExpectedBodies(t *testing.T) {
	carries, plain := officeAllExpectedBodies()
	compared := 0
	for _, set := range []struct {
		want   bool
		bodies []string
	}{{true, carries}, {false, plain}} {
		for _, body := range set.bodies {
			got, comparable := officeReferenceVerdict([]byte(body))
			if !comparable {
				continue
			}
			compared++
			require.Equal(t, set.want, got, body)
		}
	}
	t.Logf("%d of %d bodies compared", compared, len(carries)+len(plain))
	require.Greater(t, compared, (len(carries)+len(plain))*9/10)
}

// 字符串的解码是手写的，逐个转义写法和 encoding/json 对照。
func TestRequestFeatureDecodeString_MatchesEncodingJSON(t *testing.T) {
	pieces := []string{
		"a", "Z", "0", " ", ".", ";", ",", ":", "é", "长", "😀", "\u2028", "ſ",
		`\"`, `\\`, `\/`, `\b`, `\f`, `\n`, `\r`, `\t`,
		`\u0041`, `\u00e9`, `\u00E9`, `\u957f`, `\u0000`, `\ufffd`, `\u2029`,
		// 代理对：成对的、落单的、顺序反了的、后面跟着别的转义的。
		`\ud83d\ude00`, `\uD83D\uDE00`, `\ud83d`, `\ude00`, `\ud83d\u0041`, `\ude00\ud83d`, `\ud83d\ud83d\ude00`, `\ud83dx`, `\ud83d\n`,
	}
	rng := rand.New(rand.NewSource(20261229))
	for n := 0; n < 20000; n++ {
		var raw strings.Builder
		for count := rng.Intn(10); count > 0; count-- {
			raw.WriteString(pieces[rng.Intn(len(pieces))])
		}
		var want string
		require.NoError(t, json.Unmarshal([]byte(`"`+raw.String()+`"`), &want), raw.String())

		got, complete := requestFeatureDecodeString([]byte(raw.String()), raw.Len())
		require.True(t, complete)
		require.Equal(t, want, string(got), "%s", raw.String())

		// 只读开头一段时，读出来的东西只取决于这一段：后面有没有别的字节、是什么，都不影响。
		for limit := 0; limit < raw.Len(); limit++ {
			prefix, complete := requestFeatureDecodeString([]byte(raw.String()), limit)
			require.False(t, complete)
			alone, _ := requestFeatureDecodeString([]byte(raw.String())[:limit:limit], limit)
			require.Equal(t, string(alone), string(prefix), "%s cut at %d", raw.String(), limit)
		}
	}
}

// 随机生成的合法请求体，扫描器的结论要和参照实现一致。
func TestDetectRequestFeatures_MatchesReference(t *testing.T) {
	const total = 40000
	rng := rand.New(rand.NewSource(20261229))
	generator := officeBodyGenerator{rng: rng}
	shapes := []string{"gemini", "chat completions", "responses", "messages"}
	counts := map[string]int{}
	var mismatches []string
	bytesTotal := 0
	for n := 0; n < total; n++ {
		shape := shapes[n%len(shapes)]
		body := officeEncodeBody(rng, generator.body(shape))
		bytesTotal += len(body)
		require.True(t, json.Valid(bytes.TrimPrefix(body, []byte("\uFEFF"))), "the generator wrote invalid JSON: %s", body)

		want, comparable := officeReferenceVerdict(body)
		if !comparable {
			counts["beyond the read limits"]++
			continue
		}
		got := DetectRequestFeatures(body) != nil
		if want {
			counts[shape+" carries"]++
		} else {
			counts[shape+" plain"]++
		}
		if got != want {
			counts["mismatch"]++
			if len(mismatches) < 8 {
				mismatches = append(mismatches, fmt.Sprintf("scanner %v, reference %v:\n%s", got, want, body))
			}
		}
	}
	t.Logf("%d bodies, %d bytes on average: %v", total, bytesTotal/total, counts)
	for _, mismatch := range mismatches {
		t.Error(mismatch)
	}
	require.Zero(t, counts["mismatch"])
	for _, shape := range shapes {
		require.Greater(t, counts[shape+" carries"], total/len(shapes)/5, shape)
		require.Greater(t, counts[shape+" plain"], total/len(shapes)/5, shape)
	}
	require.Less(t, counts["beyond the read limits"], total/20)
}

// officeBodyGenerator 随机生成四种协议形态的请求体。它不管生成的东西算不算带了 Office 文档
// （那由参照实现来判），只管把类型、文件名、链接这些字样撒在各种位置上：真正的附件位置、
// 正文、工具声明、工具调用的参数和结果，以及写错了类型或层级的地方。
type officeBodyGenerator struct {
	rng *rand.Rand
}

func (g *officeBodyGenerator) chance(percent int) bool { return g.rng.Intn(100) < percent }

func (g *officeBodyGenerator) pick(options ...string) string {
	return options[g.rng.Intn(len(options))]
}

func officeObject(members ...any) officeRefObject {
	object := make(officeRefObject, 0, len(members)/2)
	for i := 0; i < len(members); i += 2 {
		object = append(object, officeRefMember{key: members[i].(string), value: members[i+1]})
	}
	return object
}

var (
	officeGenMediaTypes = []string{
		"application/msword", "application/rtf", "text/rtf", "application/vnd.ms-excel", "application/vnd.ms-powerpoint",
		officeTestDocx, officeTestXlsx, officeTestPptx,
		"application/vnd.oasis.opendocument.text", "application/x-vnd.oasis.opendocument.spreadsheet",
		"application/vnd.ms-excel.sheet.macroEnabled.12", "application/vnd.ms-word.document.macroEnabled.12",
		"application/x-msexcel", "application/mspowerpoint", "application/msword-template", "application/vnd.ms-word",
		"application/x-rtf", "text/richtext", "application/excel", "application/x-excel", "application/doc",
		"application/vnd.ms-office", "application/x-tika-msoffice", "application/x-tika-ooxml", "application/x-ole-storage",
		"application/wps-office.docx", "application/wps-office.et",

		"application/pdf", "image/png", "audio/wav", "text/plain", "application/json", "application/octet-stream",
		"application/zip", "application/rtf+xml", "application/mswordx", "application/vnd.ms-works",
		"application/wps-office", "application/wps-office.", "application/vnd.ms-officex", "text/richtext+xml", "application/docs",
		"application/vnd.ms-excelx", "application/vnd.ms-outlook", "application/vnd.openxmlformats-officedocument.",
		"application/vnd.openxmlformats-package.relationships+xml", "x-application/msword", "application/ msword",
		"application/pdf", "image/png", "image/jpeg", "",
	}
	officeGenFileNames = []string{
		"report.docx", "a.doc", "Q4 报表.XLSX", "slides.pptx", "book.xlsm", "notes.odt", "memo.rtf", "show.ppsx",
		".docx", "archive.tar.docx", "sheet.xls", "deck.ppt", "list.ods",
		"addin.xlam", "old.xla", "one.sldx", "tools.ppam", "flat.fodt", "文字.wps", "表格.et", "演示.dps",
		"a.docx.", "a.docx. .", `"report.docx"`, `'a.xls'`, `"a.rtf".`,

		"report.pdf", "notes.txt", "photo.png", "docx", "report.docx.pdf", "a.dot", "a.pot", "report",
		"a.docxx", "data.csv", "", "a.docx/", "dir.docx/readme", "report.pdf", "scan.jpg",
		"a.fodg", "a.etc", "a.dot.", `"a.pdf"`, `a.docx".pdf`, "a.xl", "...", "example.com",
	}
	officeGenTypes = []string{
		"text", "image_url", "file", "input_file", "input_text", "input_image", "document", "image", "tool_use",
		"tool_result", "base64", "url", "content", "message", "function_call", "function_call_output", "FILE", "Document",
	}
	// 扫描器认识的全部键名，加上几个长得像的。
	officeGenKeys = []string{
		"contents", "messages", "input", "content", "systemInstruction", "system_instruction",
		"request", "requests", "generateContentRequest", "generate_content_request",
		"parts", "output", "functionResponse", "function_response",
		"inlineData", "inline_data", "fileData", "file", "input_file", "source", "file_data", "image_url", "file_url",
		"file_id", "type", "mimeType", "mime_type", "media_type", "filename", "file_name", "displayName", "display_name",
		"name", "url", "fileUri", "file_uri", "data", "text",
		"title", "format", "prompt", "variables",
		"mediaType", "args", "response", "arguments", "tools", "metadata", "Contents", "PARTS", "mime type", "",
	}
	officeGenSpaces = []string{" ", "\t", "\n", "\r\n", "  ", "\u00a0", "\u3000", "\u2003"}
)

// mangle 给一个类型或文件名换种写法：大小写、两侧空白、长得像的字符、非法的 UTF-8。
func (g *officeBodyGenerator) mangle(value string) string {
	if g.chance(15) {
		switch g.rng.Intn(3) {
		case 0:
			value = strings.ToUpper(value)
		case 1:
			value = strings.Replace(strings.ToUpper(value), "A", "a", -1)
		default:
			value = strings.Map(func(r rune) rune {
				if r >= 'a' && r <= 'z' && g.chance(40) {
					return r - ('a' - 'A')
				}
				return r
			}, value)
		}
	}
	if g.chance(10) {
		value = g.pick(officeGenSpaces...) + value
	}
	if g.chance(10) {
		value += g.pick(officeGenSpaces...)
	}
	if g.chance(4) {
		// ſ 和 K（开尔文符号）按 Unicode 的大小写折叠分别等于 s 和 k，但它们不是 ASCII 字母。
		if g.chance(50) {
			value = strings.Replace(value, "s", "ſ", 1)
		} else {
			value = strings.Replace(value, "k", "\u212a", 1)
		}
	}
	if g.chance(3) {
		value += g.pick("x", ".", "/", "é", "\xff", "\u200b")
	}
	if g.chance(4) {
		// 引号和结尾的点：文件名取扩展名之前会去掉，类型不会。
		value = g.pick(`"`, `'`, "") + value + g.pick(`"`, `'`, ".", "..", `".`, ". ")
	}
	return value
}

func (g *officeBodyGenerator) mediaType() string {
	value := g.mangle(officeGenMediaTypes[g.rng.Intn(len(officeGenMediaTypes))])
	if g.chance(10) {
		value += g.pick(";charset=binary", "; x=y", ";", " ;base64", ";a.docx")
	}
	return value
}

func (g *officeBodyGenerator) fileName() string {
	value := officeGenFileNames[g.rng.Intn(len(officeGenFileNames))]
	if g.chance(10) {
		value = g.pick(`C:\Users\me\`, "dir/sub/", "../", "my.files/") + value
	}
	return g.mangle(value)
}

// payload 是附件数据：多数很短，少数长过扫描器读开头的那一段，偶尔是一份真的文件。
func (g *officeBodyGenerator) payload() string {
	const unit = "QUJDapplication/mswordRC9hfilenameQQ"
	switch n := g.rng.Intn(100); {
	case n < 4:
		return g.filePayload()
	case n < 85:
		return unit[:4+g.rng.Intn(len(unit)-4)]
	case n < 95:
		return strings.Repeat(unit, 10+g.rng.Intn(30))
	default:
		return strings.Repeat(unit, 130+g.rng.Intn(130))
	}
}

// filePayload 是一份真文件的 Base64：一半上下是 Office 文档，其余是别的压缩包、图片、PDF。
// 写法随机：哪套字符集、补不补位、折不折行、前面有没有空白和 data URL 的头、截在哪里。
func (g *officeBodyGenerator) filePayload() string {
	fixtures := officePayloadFixtures()
	content := fixtures[g.rng.Intn(len(fixtures))].content
	if g.chance(25) {
		content = content[:g.rng.Intn(len(content)+1)]
	}
	text := []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}[g.rng.Intn(4)].EncodeToString(content)
	if g.chance(10) {
		var wrapped strings.Builder
		for len(text) > 76 {
			wrapped.WriteString(text[:76] + g.pick("\n", "\r\n"))
			text = text[76:]
		}
		text = wrapped.String() + text
	}
	if g.chance(8) {
		text = text[:g.rng.Intn(len(text)+1)] + g.pick("", " 这是什么文件", "=", "\"", "é")
	}
	if g.chance(35) {
		header := g.pick("data:", "data:", "DATA:", "Data:") + g.pick("", "application/zip", "application/octet-stream", "image/png", g.mediaType())
		text = header + g.pick(";base64,", ";base64,", ",", ";charset=utf-8;base64,", ";name=a,b;base64,", ";", " ") + text
	}
	switch n := g.rng.Intn(100); {
	case n < 10:
		text = g.pick(" ", "\n", "\t\r\n ", "\u00a0") + text
	case n < 14:
		// 前面的空白长到读取上限附近。
		text = strings.Repeat(g.pick(" ", "\n"), g.rng.Intn(2600)) + text
	}
	return text
}

func (g *officeBodyGenerator) dataURL() string {
	scheme := g.pick("data:", "data:", "data:", "data:", "DATA:", "Data:", " data:", "\ndata:", "data", "\u00a0data:")
	separator := g.pick(";base64,", ";base64,", ";base64,", ",", ";", "", ";charset=utf-8;base64,")
	return scheme + g.mediaType() + separator + g.payload()
}

// linkName 是链接路径的最后一段：一个文件名，偶尔换成百分号编码，带上分号参数或结尾的斜杠。
func (g *officeBodyGenerator) linkName() string {
	name := g.fileName()
	switch n := g.rng.Intn(100); {
	case n < 8:
		return strings.ReplaceAll(name, ".", g.pick("%2E", "%2e"))
	case n < 16:
		return url.PathEscape(name)
	case n < 20:
		// 编码两遍的只解一遍，解出来的不是文件名。
		return url.PathEscape(url.PathEscape(name))
	case n < 25:
		return name + g.pick("%20", "%", "%2", "%zz", "%00.png", "%2Fx", "%2f")
	case n < 33:
		return name + g.pick(";v=1", ";jsessionid=abc.def", ";", ";name=a.docx", ";a.docx/")
	case n < 43:
		return name + g.pick("/", "//", "/ ", "/.")
	}
	return name
}

// queryValue 是查询串里一个参数的值：文件名、另一个链接、Content-Disposition，或者不相干的东西。
func (g *officeBodyGenerator) queryValue() string {
	switch n := g.rng.Intn(100); {
	case n < 30:
		return g.fileName()
	case n < 45:
		return url.QueryEscape(g.fileName())
	case n < 55:
		return url.QueryEscape("https://files.example/" + g.linkName() + g.pick("", "?sig=abc&e=1", "#p"))
	case n < 63:
		return "https://files.example/" + g.linkName()
	case n < 73:
		return url.QueryEscape(g.pick(`attachment; filename="`, `inline;filename=`, `attachment; filename*=UTF-8''`) + g.fileName() + g.pick(`"`, ""))
	case n < 80:
		if g.chance(50) {
			return url.QueryEscape(g.hostLink())
		}
		return g.hostLink()
	case n < 90:
		return g.pick("1", "abc.def", "", "docx", "a%2", "true", "+", "%", "example.com")
	}
	return g.mediaType()
}

func (g *officeBodyGenerator) query() string {
	parameters := []string{}
	for count := 1 + g.rng.Intn(3); count > 0; count-- {
		switch g.rng.Intn(8) {
		case 0:
			parameters = append(parameters, g.queryValue())
		case 1:
			// 文件名写在参数名的位置上，不算。
			parameters = append(parameters, g.fileName()+"="+g.pick("1", ""))
		default:
			parameters = append(parameters, g.pick("file", "name", "src", "url", "sig", "v", "response-content-disposition")+"="+g.queryValue())
		}
	}
	return "?" + strings.Join(parameters, g.pick("&", "&", "&", ";"))
}

// hostLink 是一个主机名长得像文件名的链接：有的没有路径，有的路径或查询串里另有文件名。
func (g *officeBodyGenerator) hostLink() string {
	host := g.pick("example.et", "cdn.gov.et", "u:p@example.et:8443", "files.example.wps", "report.docx", "[::1]:8443", "")
	prefix := g.pick("https://", "https://", "HTTPS://", "//", "gs://", " https://", "https:/", "https:", "", "svn+ssh://")
	suffix := g.pick("", "", "/", "//", "?x=1", "#a.docx", "/a.et", "/"+g.linkName(), "?file="+g.fileName(), "/dir/", ";a.docx")
	return prefix + host + suffix
}

func (g *officeBodyGenerator) link() string {
	var value string
	switch g.rng.Intn(9) {
	case 0, 1, 2:
		return g.dataURL()
	case 8:
		value = g.hostLink()
	case 3, 4:
		value = "https://files.example/" + g.pick("", "a/b/", "v1.2/", "docs.docx/") + g.linkName()
	case 5:
		value = "https://files.example/" + g.pick("download", "thumbnail", "export.pdf", "v1/files/abc") + g.query()
	case 6:
		value = g.pick("gs://bucket/", "https://generativelanguage.googleapis.com/v1beta/files/", "file:///tmp/") + g.pick("abc123", g.linkName())
	default:
		value = g.fileName()
	}
	switch n := g.rng.Intn(100); {
	case n < 15:
		value += g.pick("?sig=abc", "?x=1&name=", "?", "?download=1&file=") + g.pick("", g.fileName())
	case n < 30:
		value += g.query()
	}
	if g.chance(15) {
		value += "#" + g.pick("page=2", "", g.fileName(), "?file="+g.fileName())
	}
	return value
}

func (g *officeBodyGenerator) text() string {
	switch g.rng.Intn(12) {
	case 0:
		return "请读一下 " + g.fileName()
	case 1:
		return g.mediaType() + " is a media type"
	case 2:
		return `{"filename":"a.docx","mimeType":"application/msword"}`
	case 3:
		return g.dataURL()
	case 4:
		return `C:\dir\`
	case 5:
		return `say "hi" and \"bye\"\\`
	case 6:
		return "héllo 你好 😀 \u2028"
	case 7:
		return ""
	case 8:
		return g.fileName()
	case 9:
		// 正文里套着很多层引号，转义密集。
		return strings.Repeat(`{\"mimeType\":\"application/msword\",\"name\":"a.docx"} `, 1+g.rng.Intn(40))
	case 10:
		return "line one\nline two\ttabbed\r\n\x00\x1f"
	default:
		if g.chance(15) {
			// 正文整个就是一份文件的 Base64，或者以它开头。
			return g.filePayload() + g.pick("", "", " 读一下")
		}
		return "plain words"
	}
}

func (g *officeBodyGenerator) anyString() string {
	switch g.rng.Intn(6) {
	case 0:
		return g.mediaType()
	case 1:
		return g.fileName()
	case 2:
		return g.link()
	case 3:
		return g.pick(officeGenTypes...)
	case 4:
		return g.payload()
	default:
		return g.text()
	}
}

func (g *officeBodyGenerator) scalar() any {
	switch g.rng.Intn(10) {
	case 0:
		return json.Number(g.pick("0", "-1", "3.14", "1e9", "-0.5E-3", "12345678901234567890"))
	case 1:
		return g.chance(50)
	case 2:
		return nil
	default:
		return g.anyString()
	}
}

// junk 是任意的 JSON：工具的参数、返回值、声明，或者被放错位置的东西。
func (g *officeBodyGenerator) junk(depth int) any {
	switch {
	case depth <= 0 || g.chance(40):
		return g.scalar()
	case g.chance(40):
		elements := []any{}
		for count := g.rng.Intn(4); count > 0; count-- {
			elements = append(elements, g.junk(depth-1))
		}
		return elements
	default:
		object := officeRefObject{}
		for count := g.rng.Intn(4); count > 0; count-- {
			object = append(object, officeRefMember{key: g.pick(officeGenKeys...), value: g.junk(depth - 1)})
		}
		return object
	}
}

// finish 给一个对象收尾：偶尔塞进放错位置的键、重复的键，再把键的顺序打乱。
func (g *officeBodyGenerator) finish(object officeRefObject) officeRefObject {
	if g.chance(12) {
		for count := 1 + g.rng.Intn(2); count > 0; count-- {
			object = append(object, officeRefMember{key: g.pick(officeGenKeys...), value: g.junk(2)})
		}
	}
	if len(object) > 0 && g.chance(3) {
		repeated := object[g.rng.Intn(len(object))]
		if g.chance(50) {
			repeated.value = g.junk(2)
		}
		object = append(object, repeated)
	}
	if g.chance(70) {
		g.rng.Shuffle(len(object), func(i, j int) { object[i], object[j] = object[j], object[i] })
	}
	return object
}

// nest 偶尔把一个内容块套进几层容器里，其中一部分套到深度上限附近。
func (g *officeBodyGenerator) nest(block officeRefObject) officeRefObject {
	levels := 0
	switch n := g.rng.Intn(100); {
	case n < 6:
		levels = 25 + g.rng.Intn(10)
	case n < 16:
		levels = 1 + g.rng.Intn(3)
	}
	for ; levels > 0; levels-- {
		siblings := []any{block}
		if g.chance(20) {
			siblings = []any{officeObject("type", "text", "text", g.text()), block}
		}
		var inner any = siblings
		if g.chance(10) {
			inner = block
		}
		block = officeObject("type", g.pick("tool_result", "message", "function_call_output"), g.pick("content", "content", "parts", "output"), inner)
	}
	return block
}

func (g *officeBodyGenerator) list(build func() officeRefObject, most int) []any {
	elements := []any{}
	for count := 1 + g.rng.Intn(most); count > 0; count-- {
		elements = append(elements, g.nest(g.finish(build())))
	}
	if g.chance(5) {
		elements = append(elements, g.junk(2))
	}
	return elements
}

func (g *officeBodyGenerator) geminiPart(level int) officeRefObject {
	mimeKey := g.pick("mimeType", "mimeType", "mime_type")
	switch g.rng.Intn(10) {
	case 0, 1, 2:
		return officeObject("text", g.text())
	case 3, 4:
		inline := officeObject(mimeKey, g.mediaType(), "data", g.payload())
		if g.chance(10) {
			inline = append(inline, officeRefMember{key: g.pick("displayName", "display_name"), value: g.fileName()})
		}
		return officeObject(g.pick("inlineData", "inlineData", "inline_data"), g.finish(inline))
	case 5, 6:
		file := officeObject(mimeKey, g.mediaType(), g.pick("fileUri", "fileUri", "file_uri"), g.link())
		if g.chance(20) {
			file = append(file, officeRefMember{key: g.pick("displayName", "display_name"), value: g.fileName()})
		}
		return officeObject(g.pick("fileData", "fileData", "file_data"), g.finish(file))
	case 7:
		return officeObject("functionCall", officeObject("name", g.anyString(), "args", g.junk(3)))
	case 8:
		response := officeObject("name", g.anyString(), "response", g.junk(3))
		if level > 0 && g.chance(50) {
			response = append(response, officeRefMember{key: "parts", value: g.list(func() officeRefObject { return g.geminiPart(level - 1) }, 2)})
		}
		return officeObject(g.pick("functionResponse", "functionResponse", "function_response"), g.finish(response))
	default:
		return officeObject("thought", true, "text", g.text(), "thoughtSignature", g.payload())
	}
}

func (g *officeBodyGenerator) geminiBody() officeRefObject {
	parts := func() []any { return g.list(func() officeRefObject { return g.geminiPart(2) }, 4) }
	contents := []any{}
	for count := 1 + g.rng.Intn(3); count > 0; count-- {
		contents = append(contents, g.finish(officeObject("role", g.pick("user", "model"), "parts", parts())))
	}
	body := officeObject("contents", contents)
	if g.chance(30) {
		body = append(body, officeRefMember{key: g.pick("systemInstruction", "system_instruction"), value: officeObject("parts", parts())})
	}
	if g.chance(40) {
		body = append(body, officeRefMember{key: "tools", value: []any{officeObject("functionDeclarations", []any{officeObject("name", g.anyString(), "parameters", g.junk(3))})}})
	}
	if g.chance(30) {
		body = append(body, officeRefMember{key: "generationConfig", value: g.junk(2)})
	}
	body = g.finish(body)
	switch n := g.rng.Intn(100); {
	case n < 8:
		return officeObject("request", body)
	case n < 12:
		return officeObject("requests", []any{officeObject("request", officeObject("contents", []any{officeObject("parts", parts())})), officeObject("request", body)})
	case n < 15:
		return officeObject("model", "models/gemini-2.5-pro", g.pick("generateContentRequest", "generate_content_request"), body)
	}
	return body
}

func (g *officeBodyGenerator) fileData() string {
	if g.chance(60) {
		return g.dataURL()
	}
	return g.payload()
}

// inputFile 是 Chat Completions 的 file 对象或 Responses 的 input_file 块里那几个字段的随机子集。
func (g *officeBodyGenerator) inputFile(object officeRefObject) officeRefObject {
	if g.chance(60) {
		object = append(object, officeRefMember{key: g.pick("filename", "filename", "file_name", "name"), value: g.fileName()})
	}
	if g.chance(60) {
		object = append(object, officeRefMember{key: "file_data", value: g.fileData()})
	}
	if g.chance(25) {
		object = append(object, officeRefMember{key: "file_url", value: g.link()})
	}
	if g.chance(30) {
		object = append(object, officeRefMember{key: "file_id", value: "file-abc123"})
	}
	if g.chance(15) {
		// 经 LiteLLM 转发的请求把类型放在 format 里。
		object = append(object, officeRefMember{key: "format", value: g.mediaType()})
	}
	return object
}

func (g *officeBodyGenerator) chatBlock() officeRefObject {
	switch g.rng.Intn(10) {
	case 0, 1, 2:
		return officeObject("type", "text", "text", g.text())
	case 3, 4:
		if g.chance(20) {
			return officeObject("type", "image_url", "image_url", g.link())
		}
		return officeObject("type", "image_url", "image_url", g.finish(officeObject("url", g.link(), "detail", "auto")))
	case 5, 6, 7:
		return officeObject("type", "file", "file", g.finish(g.inputFile(nil)))
	case 8:
		return officeObject("type", "input_audio", "input_audio", officeObject("data", g.payload(), "format", "wav"))
	default:
		return g.responsesBlock()
	}
}

func (g *officeBodyGenerator) chatBody() officeRefObject {
	messages := []any{}
	for count := 1 + g.rng.Intn(4); count > 0; count-- {
		message := officeObject("role", g.pick("system", "user", "user", "assistant", "tool"))
		if g.chance(35) {
			message = append(message, officeRefMember{key: "content", value: g.text()})
		} else {
			message = append(message, officeRefMember{key: "content", value: g.list(g.chatBlock, 4)})
		}
		if g.chance(15) {
			message = append(message, officeRefMember{key: "name", value: g.anyString()})
		}
		if g.chance(20) {
			call := officeObject("id", "call_1", "type", "function", "function", officeObject("name", g.anyString(), "arguments", g.text()))
			message = append(message, officeRefMember{key: "tool_calls", value: []any{call}}, officeRefMember{key: "tool_call_id", value: "call_1"})
		}
		messages = append(messages, g.finish(message))
	}
	body := officeObject("model", "gpt-5", "messages", messages, "stream", g.chance(50))
	if g.chance(35) {
		body = append(body, officeRefMember{key: "tools", value: g.junk(4)})
	}
	if g.chance(15) {
		body = append(body, officeRefMember{key: "metadata", value: g.junk(2)})
	}
	return g.finish(body)
}

func (g *officeBodyGenerator) responsesBlock() officeRefObject {
	switch g.rng.Intn(8) {
	case 0, 1:
		return officeObject("type", "input_text", "text", g.text())
	case 2:
		return officeObject("type", "input_image", "image_url", g.link(), "detail", "auto")
	case 3, 4, 5, 6:
		return g.inputFile(officeObject("type", "input_file"))
	default:
		return officeObject("type", "output_text", "text", g.text(), "annotations", g.junk(2))
	}
}

func (g *officeBodyGenerator) responsesBody() officeRefObject {
	blocks := func() []any { return g.list(g.responsesBlock, 4) }
	var input any = g.text()
	if g.chance(85) {
		items := []any{}
		for count := 1 + g.rng.Intn(4); count > 0; count-- {
			var item officeRefObject
			switch g.rng.Intn(10) {
			case 0:
				item = officeObject("type", "function_call", "name", g.anyString(), "arguments", g.text(), "call_id", "call_1")
			case 1, 2:
				item = officeObject("type", "function_call_output", "call_id", "call_1")
				if g.chance(50) {
					item = append(item, officeRefMember{key: "output", value: g.text()})
				} else {
					item = append(item, officeRefMember{key: "output", value: blocks()})
				}
			case 3:
				item = officeObject("type", "reasoning", "summary", []any{officeObject("type", "summary_text", "text", g.text())}, "encrypted_content", g.payload())
			case 4:
				item = officeObject("type", "item_reference", "id", "msg_1")
			default:
				item = officeObject("role", g.pick("user", "assistant", "developer"))
				if g.chance(70) {
					item = append(item, officeRefMember{key: "type", value: "message"})
				}
				if g.chance(15) {
					item = append(item, officeRefMember{key: "content", value: g.text()})
				} else {
					item = append(item, officeRefMember{key: "content", value: blocks()})
				}
			}
			items = append(items, g.finish(item))
		}
		input = items
	}
	body := officeObject("model", "gpt-5", "input", input)
	if g.chance(40) {
		body = append(body, officeRefMember{key: "instructions", value: g.text()})
	}
	if g.chance(30) {
		body = append(body, officeRefMember{key: "tools", value: g.junk(4)})
	}
	if g.chance(20) {
		body = append(body, officeRefMember{key: "prompt", value: g.prompt()})
	}
	return g.finish(body)
}

// prompt 是 Responses 的提示词模板：variables 的每个值是一段文字或一个内容块。偶尔写成别的
// 样子：旧接口里的一段文字，variables 不是对象，内容块放在 variables 之外。
func (g *officeBodyGenerator) prompt() any {
	switch n := g.rng.Intn(100); {
	case n < 8:
		return g.text()
	case n < 14:
		return []any{g.finish(officeObject("variables", officeObject("file", g.finish(g.responsesBlock()))))}
	case n < 22:
		return officeObject("id", "pmpt_1", "variables", g.junk(3))
	}
	variables := officeRefObject{}
	for count := g.rng.Intn(4); count > 0; count-- {
		var value any
		switch g.rng.Intn(6) {
		case 0:
			value = g.anyString()
		case 1:
			value = g.junk(2)
		case 2:
			value = g.list(g.responsesBlock, 2)
		default:
			value = g.finish(g.responsesBlock())
		}
		variables = append(variables, officeRefMember{key: g.pick("report", "city", "file", "content", "input", "variables"), value: value})
	}
	prompt := officeObject("id", "pmpt_1", "version", "2", "variables", variables)
	if g.chance(15) {
		prompt = append(prompt, officeRefMember{key: g.pick("metadata", "input", "content"), value: g.finish(g.responsesBlock())})
	}
	return g.finish(prompt)
}

func (g *officeBodyGenerator) messagesBlock(level int) officeRefObject {
	blocks := func() any {
		if level <= 0 || g.chance(30) {
			return g.text()
		}
		return g.list(func() officeRefObject { return g.messagesBlock(level - 1) }, 3)
	}
	switch g.rng.Intn(12) {
	case 0, 1, 2:
		return officeObject("type", "text", "text", g.text())
	case 3:
		if g.chance(50) {
			return officeObject("type", "image", "source", officeObject("type", "url", "url", g.link()))
		}
		return officeObject("type", "image", "source", g.finish(officeObject("type", "base64", "media_type", g.mediaType(), "data", g.payload())))
	case 4, 5, 6, 7:
		var source officeRefObject
		switch g.rng.Intn(6) {
		case 0, 1:
			source = officeObject("type", "base64", "media_type", g.mediaType(), "data", g.fileData())
		case 2:
			source = officeObject("type", "text", "media_type", "text/plain", "data", g.text())
		case 3:
			source = officeObject("type", "url", "url", g.link())
		case 4:
			source = officeObject("type", "content", "content", blocks())
		default:
			source = officeObject("type", "file", "file_id", "file_1")
		}
		document := officeObject("type", "document", "source", g.finish(source))
		if g.chance(30) {
			document = append(document, officeRefMember{key: "title", value: g.fileName()})
		}
		if g.chance(20) {
			document = append(document, officeRefMember{key: "context", value: g.text()})
		}
		if g.chance(10) {
			document = append(document, officeRefMember{key: "name", value: g.fileName()})
		}
		return document
	case 8:
		return officeObject("type", "tool_use", "id", "toolu_1", "name", g.anyString(), "input", g.junk(3))
	case 9, 10:
		return officeObject("type", "tool_result", "tool_use_id", "toolu_1", "content", blocks())
	default:
		if g.chance(50) {
			return officeObject("type", "container_upload", "file_id", "file_1")
		}
		return officeObject("type", "thinking", "thinking", g.text(), "signature", g.payload())
	}
}

func (g *officeBodyGenerator) messagesBody() officeRefObject {
	messages := []any{}
	for count := 1 + g.rng.Intn(4); count > 0; count-- {
		message := officeObject("role", g.pick("user", "assistant"))
		if g.chance(25) {
			message = append(message, officeRefMember{key: "content", value: g.text()})
		} else {
			message = append(message, officeRefMember{key: "content", value: g.list(func() officeRefObject { return g.messagesBlock(2) }, 4)})
		}
		messages = append(messages, g.finish(message))
	}
	body := officeObject("model", "claude-sonnet-4-5", "max_tokens", json.Number("1024"), "messages", messages)
	if g.chance(50) {
		if g.chance(50) {
			body = append(body, officeRefMember{key: "system", value: g.text()})
		} else {
			body = append(body, officeRefMember{key: "system", value: []any{officeObject("type", "text", "text", g.text()), g.messagesBlock(1)}})
		}
	}
	if g.chance(35) {
		body = append(body, officeRefMember{key: "tools", value: []any{officeObject("name", g.anyString(), "description", g.text(), "input_schema", g.junk(3))}})
	}
	if g.chance(10) {
		body = append(body, officeRefMember{key: "metadata", value: g.junk(2)})
	}
	return g.finish(body)
}

func (g *officeBodyGenerator) body(shape string) officeRefObject {
	switch shape {
	case "gemini":
		return g.geminiBody()
	case "chat completions":
		return g.chatBody()
	case "responses":
		return g.responsesBody()
	default:
		return g.messagesBody()
	}
}

// officeEncodeBody 把生成的树写成 JSON，写法随机：分隔符两边加不加空白，字符串里哪些字符
// 写成转义、用哪一种转义，键名换不换大小写，最前面有没有 BOM。
func officeEncodeBody(rng *rand.Rand, value any) []byte {
	writer := officeBodyWriter{rng: rng, loose: rng.Intn(100) < 40, recase: rng.Intn(100) < 30}
	if rng.Intn(100) < 3 {
		writer.out = append(writer.out, "\uFEFF"...)
	}
	writer.value(value)
	return writer.out
}

type officeBodyWriter struct {
	rng    *rand.Rand
	out    []byte
	loose  bool
	recase bool // 这份请求体里的键名会被换大小写
}

func (w *officeBodyWriter) space() {
	if w.loose && w.rng.Intn(3) == 0 {
		w.out = append(w.out, []string{" ", "\n", "\t", "\r\n", "  ", " \n\t"}[w.rng.Intn(6)]...)
	}
}

func (w *officeBodyWriter) value(value any) {
	switch value := value.(type) {
	case officeRefObject:
		w.out = append(w.out, '{')
		for index, member := range value {
			if index > 0 {
				w.out = append(w.out, ',')
			}
			w.space()
			w.text(w.key(member.key))
			w.space()
			w.out = append(w.out, ':')
			w.space()
			w.value(member.value)
			w.space()
		}
		w.space()
		w.out = append(w.out, '}')
	case []any:
		w.out = append(w.out, '[')
		for index, element := range value {
			if index > 0 {
				w.out = append(w.out, ',')
			}
			w.space()
			w.value(element)
			w.space()
		}
		w.space()
		w.out = append(w.out, ']')
	case string:
		w.text(value)
	case json.Number:
		w.out = append(w.out, value...)
	case bool:
		w.out = strconv.AppendBool(w.out, value)
	default:
		w.out = append(w.out, "null"...)
	}
}

// key 偶尔给键名换个大小写，或者换进一个长得像的字符：前者扫描器照样认，后者不认。
func (w *officeBodyWriter) key(key string) string {
	if !w.recase {
		return key
	}
	switch n := w.rng.Intn(100); {
	case n < 5:
		return strings.ToUpper(key)
	case n < 10:
		return strings.ToLower(key)
	case n < 15 && key != "":
		return strings.ToUpper(key[:1]) + key[1:]
	case n < 20:
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' && w.rng.Intn(3) == 0 {
				return r - ('a' - 'A')
			}
			return r
		}, key)
	case n < 22:
		// ſ 按 Unicode 的大小写折叠等于 s，但它不是 ASCII 字母。
		return strings.Replace(key, "s", "ſ", 1)
	}
	return key
}

func (w *officeBodyWriter) escape(r rune) {
	units := []uint16{uint16(r)}
	if r > 0xffff {
		high, low := utf16.EncodeRune(r)
		units = []uint16{uint16(high), uint16(low)}
	}
	for _, unit := range units {
		if w.rng.Intn(2) == 0 {
			w.out = fmt.Appendf(w.out, `\u%04x`, unit)
		} else {
			w.out = fmt.Appendf(w.out, `\u%04X`, unit)
		}
	}
}

func (w *officeBodyWriter) text(value string) {
	const (
		plain   = iota // 只转义非转不可的
		slashes        // 斜杠写成 \/
		some           // 随机挑一些字符写成 \uXXXX
		all            // 每个字符都写成 \uXXXX
	)
	style := plain
	switch n := w.rng.Intn(100); {
	case n < 15:
		style = slashes
	case n < 30:
		style = some
	case n < 40 && len(value) < 600:
		style = all
	}
	shortEscapes := map[rune]string{'\b': `\b`, '\f': `\f`, '\n': `\n`, '\r': `\r`, '\t': `\t`}

	w.out = append(w.out, '"')
	for i := 0; i < len(value); {
		r, size := utf8.DecodeRuneInString(value[i:])
		if r == utf8.RuneError && size == 1 {
			// 非法的 UTF-8 字节没法写成转义，原样放进去。
			w.out = append(w.out, value[i])
			i++
			continue
		}
		i += size
		short, hasShort := shortEscapes[r]
		switch {
		case style == all, style == some && w.rng.Intn(5) == 0:
			w.escape(r)
		case r == '"':
			w.out = append(w.out, `\"`...)
		case r == '\\':
			w.out = append(w.out, `\\`...)
		case r == '/' && (style == slashes || style == some && w.rng.Intn(2) == 0):
			w.out = append(w.out, `\/`...)
		case hasShort && w.rng.Intn(4) > 0:
			w.out = append(w.out, short...)
		case r < 0x20:
			w.escape(r)
		default:
			w.out = utf8.AppendRune(w.out, r)
		}
	}
	w.out = append(w.out, '"')
}
