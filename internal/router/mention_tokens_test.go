package router

import (
	"slices"
	"testing"
)

func TestOnlyProseMentions(t *testing.T) {
	for _, test := range []struct {
		body string
		want []string
	}{
		{"@protocol-cli verify the checkpoints and reply here. @ryan FYI.", []string{"protocol-cli", "ryan"}},
		{"(@one), @two. @three-four: @reader_5! @first.last?", []string{"one", "two", "three-four", "reader_5", "first.last"}},
		{"a@work.test <x@y.test> https://host/@foo \\@operator @@agent @scope/pkg", nil},
		{"`@a` ``@b`@c``\n    @d\n> @e\n  > @f\n@real.", []string{"real"}},
		{"````lang\n@a\n```\n@b\n````\n~~~\n@c\n~~~\n@real", []string{"real"}},
		{"The quote “from @one” and 'about @two' and \"@three @four\" don't notify @real.", []string{"real"}},
	} {
		if got := mentionTokens(test.body); !slices.Equal(got, test.want) {
			t.Errorf("%q got %v, want %v", test.body, got, test.want)
		}
	}
}
