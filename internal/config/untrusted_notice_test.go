package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUntrustedConfigNoticeIsSafeToPrint(t *testing.T) {
	notice := UntrustedConfigNotice("/w/topic\u202egnp/.kwt.toml")
	assert.Contains(t, notice, `/w/topic\u202egnp/.kwt.toml`)
	assert.NotContains(t, notice, "\u202e")
}
