//go:build unit

package service

import (
	"bytes"
	"testing"
)

// FuzzRequestFeatureOfficeLink 单独测类型、文件名和链接这三条规则。输入是一个已经解出来的
// 字符串值，三条规则各看一遍：
//
//   - 不 panic，不改输入；
//   - 结论和参照实现一致：它用 strings、regexp 另写了一遍，不引用被测代码。参数多到扫描器
//     不逐个看的链接，扫描器只许多认，不许漏认；
//   - 链接只读到一半时（超过了解码上限）不会比读完整的多认出东西。
//
// 种子是三张表里的全部值。运行方式：
//
//	go test -tags unit -run '^$' -fuzz '^FuzzRequestFeatureOfficeLink$' -fuzztime 60s ./internal/service/
func FuzzRequestFeatureOfficeLink(f *testing.F) {
	for _, cases := range []func() (office, other []string){officeLinkCases, officeFileNameCases, officeMediaTypeCases} {
		office, other := cases()
		for _, value := range append(office, other...) {
			f.Add(value)
		}
	}
	for levels := 1; levels <= 4; levels++ {
		f.Add(officeNestedLink("https://files.example/get?file=a.docx&v=2", levels))
		f.Add(officeNestedLink("https://example.et", levels))
	}
	f.Fuzz(func(t *testing.T, value string) {
		// 容量收到和长度一样，读过了头会直接越界。
		input := []byte(value)
		input = input[:len(input):len(input)]

		budget := requestFeatureMaxLinkParameters
		link := requestFeatureOfficeLink(input, true, 0, &budget)
		if want := officeRefIsLink(value, 0); want != link && !(link && officeRefParameters(value) > requestFeatureMaxLinkParameters) {
			t.Fatalf("link: scanner says %v, reference says %v", link, want)
		}
		name := requestFeatureOfficeFileName(input)
		if want := officeRefIsFileName(value); want != name {
			t.Fatalf("file name: scanner says %v, reference says %v", name, want)
		}
		mediaType := requestFeatureOfficeMediaType(input)
		if want := officeRefIsMediaType(value); want != mediaType {
			t.Fatalf("media type: scanner says %v, reference says %v", mediaType, want)
		}
		if _, authority := requestFeatureLinkPath(input); authority != officeRefHasAuthority(value) {
			t.Fatalf("authority: scanner says %v, reference says %v", authority, !authority)
		}
		if !link {
			for _, cut := range []int{len(input) / 4, len(input) / 2, len(input) - 1} {
				budget := requestFeatureMaxLinkParameters
				if cut >= 0 && requestFeatureOfficeLink(input[:cut:cut], false, 0, &budget) {
					t.Fatalf("the first %d bytes hold a document name but the whole link does not", cut)
				}
			}
		}
		if !bytes.Equal(input, []byte(value)) {
			t.Fatalf("the input was modified")
		}
	})
}
