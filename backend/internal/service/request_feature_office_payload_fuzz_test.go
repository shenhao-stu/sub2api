//go:build unit

package service

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
)

// FuzzRequestFeatureOfficePayload 单独测内容嗅探。输入是字符串值两个引号之间的原文，什么
// 字节都可能有：
//
//   - 不 panic，不改输入，重复调用结论相同；
//   - 先看开头一小段再决定要不要往下看，结论和直接看整段开头一样；
//   - 原文是合法的 JSON 字符串时，结论和参照实现（encoding/json 解码，encoding/base64 解
//     数据）一致，除非结论取决于只读开头一段的那个上限。
//
// 种子是每种文件的每种写法，加上几个只是长得像的开头。运行方式：
//
//	go test -tags unit -run '^$' -fuzz '^FuzzRequestFeatureOfficePayload$' -fuzztime 60s ./internal/service/
func FuzzRequestFeatureOfficePayload(f *testing.F) {
	for _, fixture := range officePayloadFixtures() {
		for _, encoding := range officePayloadEncodings() {
			f.Add([]byte(encoding.encode(fixture.content)))
		}
		data := officeStdBase64(fixture.content)
		f.Add([]byte(data[:len(data)/2]))
		f.Add([]byte(data[:min(len(data), 41)]))
	}
	for _, seed := range []string{
		"", "UEsDB", "UEsDBBQABgAIAAAAIQ is how a docx starts", "0M8R4KGxGuE", "0M8R4KGxGu", "e1xydGY", "e1xydG",
		"data:", "data:,", "data:;base64,", `data:application\/zip;base64,UEsDBBQA`, "DATA:x,0M8R4KGxGuEAAAAA",
		` \n\t\r0M8R4KGxGuE=`, `\u0030M8R4KGxGuE`, `\ud83d\ude000M8R4KGxGuE`, `\ud83d`, `\`, `\u00`, `\x`, "e1xydGY\xff", `"`, "0M8R-_+/4KGxGuE",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		// 容量收到和长度一样，读过了头会直接越界。
		input := bytes.Clone(raw)
		input = input[:len(input):len(input)]

		got := requestFeatureOfficePayloadValue(input)
		if again := requestFeatureOfficePayloadValue(input); again != got {
			t.Fatalf("the same input gave %v and then %v", got, again)
		}
		if !bytes.Equal(input, raw) {
			t.Fatalf("the input was modified")
		}
		if requestFeatureMayBePayload(input) {
			if whole := requestFeatureOfficePayloadHead(input[:min(len(input), requestFeatureMaxPayloadHeadBytes)]); whole != got {
				t.Fatalf("the first bytes say %v, the whole head says %v", got, whole)
			}
		}

		var value string
		if json.Unmarshal(slices.Concat([]byte{'"'}, raw, []byte{'"'}), &value) != nil {
			return
		}
		var reference officeReference
		if want := reference.payload(officeRefString{value: value, raw: raw}); !reference.beyondLimits && want != got {
			t.Fatalf("scanner says %v, reference says %v", got, want)
		}
	})
}
