package feedback

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestCapBytesKeepsEnoughForTheRuneLimit(t *testing.T) {
	s := strings.Repeat("😀", 10) // 4 bytes each
	assert.Equal(t, s[:5*utf8.UTFMax], capBytes(s, 5))
	assert.Equal(t, "abc", capBytes("abc", 5))
	assert.Equal(t, "😀😀😀😀…", truncate(s, 5))
}
