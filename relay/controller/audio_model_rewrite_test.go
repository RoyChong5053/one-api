package controller

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRewriteAudioSpeechModelPreservesOtherFields(t *testing.T) {
	t.Parallel()

	body := []byte(`{"model":"kokoro","input":"你好","voice":"zf_043","speed":1.0,"response_format":"opus","extra":{"a":1}}`)
	rewritten, err := rewriteAudioSpeechModel(body, "kokoro-tts-cuda")
	require.NoError(t, err)

	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rewritten, &got))

	var model string
	require.NoError(t, json.Unmarshal(got["model"], &model))
	require.Equal(t, "kokoro-tts-cuda", model)

	var input, voice, format string
	require.NoError(t, json.Unmarshal(got["input"], &input))
	require.NoError(t, json.Unmarshal(got["voice"], &voice))
	require.NoError(t, json.Unmarshal(got["response_format"], &format))
	require.Equal(t, "你好", input)
	require.Equal(t, "zf_043", voice)
	require.Equal(t, "opus", format)
	require.JSONEq(t, `{"a":1}`, string(got["extra"]))
}

func TestRewriteAudioSpeechModelRejectsNonObject(t *testing.T) {
	t.Parallel()

	_, err := rewriteAudioSpeechModel([]byte(`["not","an","object"]`), "kokoro-tts")
	require.Error(t, err)
}
