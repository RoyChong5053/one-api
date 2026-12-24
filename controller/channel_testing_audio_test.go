package controller

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

func strPtr(s string) *string { return &s }

// setupAudioTestLogDB installs an in-memory SQLite DB for model.LOG_DB so the
// async test-log goroutines spawned by the audio probes cannot panic on a nil
// DB. The cleanup always drains pending log writes before restoring the
// original global, so teardown can never race with a probe goroutine.
func setupAudioTestLogDB(t *testing.T) {
	t.Helper()
	origLOG := model.LOG_DB
	dsn := fmt.Sprintf("file:audio_channel_test_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.LOG_DB = db
	t.Cleanup(func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var count int64
			if err := db.Model(&model.Log{}).Count(&count).Error; err == nil && count > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		model.LOG_DB = origLOG
	})
}

// TestGetChannelTestMode pins the mode-selection behaviour, including the
// pre-existing cases that must not change when audio probing was added.
func TestGetChannelTestMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		channelType int
		config      string
		want        int
	}{
		// --- unchanged legacy behaviour ---
		{"openai-compatible defaults to chat", channeltype.OpenAICompatible, "", relaymode.ChatCompletions},
		{"openai defaults to chat", channeltype.OpenAI, `{"local_model":true}`, relaymode.ChatCompletions},
		{"groq defaults include chat so chat wins", channeltype.Groq, "", relaymode.ChatCompletions},
		{"rerank only unchanged", channeltype.OpenAICompatible, `{"supported_endpoints":["rerank"]}`, relaymode.Rerank},
		{"embeddings only unchanged", channeltype.OpenAICompatible, `{"supported_endpoints":["embeddings"]}`, relaymode.Embeddings},
		{"rerank wins over audio", channeltype.OpenAICompatible, `{"supported_endpoints":["rerank","audio_speech"]}`, relaymode.Rerank},
		{"embeddings win over audio", channeltype.OpenAICompatible, `{"supported_endpoints":["embeddings","audio_speech"]}`, relaymode.Embeddings},
		{"chat wins over audio", channeltype.OpenAICompatible, `{"supported_endpoints":["chat_completions","audio_speech"]}`, relaymode.ChatCompletions},
		{"unknown endpoint falls back to chat", channeltype.OpenAICompatible, `{"supported_endpoints":["videos"]}`, relaymode.ChatCompletions},
		// --- new audio behaviour ---
		{"audio speech only", channeltype.OpenAICompatible, `{"supported_endpoints":["audio_speech"]}`, relaymode.AudioSpeech},
		{"audio transcription only", channeltype.OpenAICompatible, `{"supported_endpoints":["audio_transcription"]}`, relaymode.AudioTranscription},
		{"audio translation probes transcription", channeltype.OpenAICompatible, `{"supported_endpoints":["audio_translation"]}`, relaymode.AudioTranscription},
		{"speech preferred over transcription", channeltype.OpenAICompatible, `{"supported_endpoints":["audio_transcription","audio_speech"]}`, relaymode.AudioSpeech},
		{"endpoint names are case and space insensitive", channeltype.OpenAICompatible, `{"supported_endpoints":[" Audio_Speech "]}`, relaymode.AudioSpeech},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ch := &model.Channel{Type: tt.channelType, Config: tt.config}
			require.Equal(t, tt.want, getChannelTestMode(ch))
		})
	}
}

// TestBuildTestWAV verifies the probe payload is a well-formed 16 kHz mono
// 16-bit WAV of 0.5s silence.
func TestBuildTestWAV(t *testing.T) {
	t.Parallel()
	wav := buildTestWAV()
	require.Greater(t, len(wav), 44)
	require.Equal(t, "RIFF", string(wav[0:4]))
	require.Equal(t, uint32(len(wav)-8), binary.LittleEndian.Uint32(wav[4:8]))
	require.Equal(t, "WAVE", string(wav[8:12]))
	require.Equal(t, "fmt ", string(wav[12:16]))
	require.Equal(t, uint32(16), binary.LittleEndian.Uint32(wav[16:20]))
	require.Equal(t, uint16(1), binary.LittleEndian.Uint16(wav[20:22])) // PCM
	require.Equal(t, uint16(1), binary.LittleEndian.Uint16(wav[22:24])) // mono
	require.Equal(t, uint32(16000), binary.LittleEndian.Uint32(wav[24:28]))
	require.Equal(t, "data", string(wav[36:40]))
	dataSize := binary.LittleEndian.Uint32(wav[40:44])
	require.Equal(t, uint32(len(wav)-44), dataSize)
	require.Equal(t, 16000, int(dataSize)) // 0.5s * 16kHz * 2 bytes
	for _, b := range wav[44:] {
		require.Equal(t, byte(0), b) // silence
	}
}

// TestAudioTestTimeout verifies probes always get a sane, bounded deadline:
// long per-channel relay_timeout_sec values (tuned for real audio traffic)
// are clamped so a wedged channel cannot stall a bulk sweep, while the clamp
// still matches the tolerance real audio traffic gets (5 min).
func TestAudioTestTimeout(t *testing.T) {
	t.Parallel()
	require.Equal(t, 5*time.Minute, audioTestTimeout(&model.Channel{Config: `{"relay_timeout_sec":900}`}))
	require.Equal(t, 30*time.Second, audioTestTimeout(&model.Channel{Config: `{"relay_timeout_sec":30}`}))
	for _, cfg := range []string{"", `{"local_model":true}`, `{"local_model":true,"relay_timeout_sec":900}`} {
		got := audioTestTimeout(&model.Channel{Config: cfg})
		require.Greater(t, got, time.Duration(0))
		require.LessOrEqual(t, got, 5*time.Minute)
	}
}

func TestExtractUpstreamErrorMessage(t *testing.T) {
	t.Parallel()
	require.Equal(t, "bad thing", extractUpstreamErrorMessage([]byte(`{"error":{"message":"bad thing","type":"server_error"}}`)))
	require.Equal(t, "deck busy", extractUpstreamErrorMessage([]byte(`{"error":"deck busy"}`)))
	require.Equal(t, "plain text body", extractUpstreamErrorMessage([]byte("plain text body")))
	require.Equal(t, "", extractUpstreamErrorMessage([]byte(``)))
	long := string(bytes.Repeat([]byte("x"), 300))
	require.Equal(t, 203, len(extractUpstreamErrorMessage([]byte(long))))
}

func TestResolveAudioTestModel(t *testing.T) {
	t.Parallel()
	ch := &model.Channel{
		Models:       "kokoro-tts,kokoro",
		ModelMapping: strPtr(`{"kokoro":"kokoro-tts-cuda"}`),
	}
	require.Equal(t, "kokoro-tts", resolveAudioTestModel(ch, "kokoro-tts"))
	require.Equal(t, "kokoro-tts-cuda", resolveAudioTestModel(ch, "kokoro"))
	require.Equal(t, "kokoro-tts", resolveAudioTestModel(ch, ""))
	require.Equal(t, "kokoro-tts", resolveAudioTestModel(ch, "unknown-model"))
}

func TestFormatTranscriptionTestResult(t *testing.T) {
	t.Parallel()
	require.Equal(t, `audio_transcription ok (text: "hello")`, formatTranscriptionTestResult([]byte(`{"text":"hello"}`)))
	require.Equal(t, "audio_transcription ok (empty transcript)", formatTranscriptionTestResult([]byte(`{"text":"   "}`)))
	require.Contains(t, formatTranscriptionTestResult([]byte("not json")), "bytes")
	require.Equal(t, "audio_transcription ok (0 bytes)", formatTranscriptionTestResult([]byte(``)))
	longText := string(bytes.Repeat([]byte("测"), 100))
	msg := formatTranscriptionTestResult([]byte(fmt.Sprintf(`{"text":%q}`, longText)))
	require.Less(t, len([]rune(msg)), 100) // snippet is truncated
}

// TestTestAudioSpeechChannel runs the TTS probe against a stub upstream that
// mimics a modeldeck-backed kokoro endpoint and checks the exact wire format.
func TestTestAudioSpeechChannel(t *testing.T) {
	setupAudioTestLogDB(t)

	var mu sync.Mutex
	var gotPath, gotAuth, gotContentType string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("RIFF-fake-audio-payload"))
	}))
	defer srv.Close()

	channel := &model.Channel{
		Id:      901,
		Type:    channeltype.OpenAICompatible,
		Name:    "TTS-STUB",
		Key:     "stub-key",
		BaseURL: strPtr(srv.URL),
		Models:  "kokoro-tts,kokoro",
		Config:  `{"supported_endpoints":["audio_speech"],"local_model":true}`,
	}

	msg, err, openaiErr := testAudioSpeechChannel(context.Background(), channel, "kokoro-tts")
	require.NoError(t, err)
	require.Nil(t, openaiErr)
	require.Contains(t, msg, "audio_speech ok")
	mu.Lock()
	gotPathSnap, gotAuthSnap, gotContentTypeSnap, gotBodySnap := gotPath, gotAuth, gotContentType, gotBody
	mu.Unlock()
	require.Equal(t, "/v1/audio/speech", gotPathSnap)
	require.Equal(t, "Bearer stub-key", gotAuthSnap)
	require.Equal(t, "application/json", gotContentTypeSnap)
	require.Equal(t, "kokoro-tts", gotBodySnap["model"])
	require.NotEmpty(t, gotBodySnap["input"])
	require.Equal(t, "alloy", gotBodySnap["voice"])

	// The probe records a test log entry visible to the admin log page.
	require.Eventually(t, func() bool {
		var count int64
		err := model.LOG_DB.Model(&model.Log{}).Where("channel_id = ?", 901).Count(&count).Error
		return err == nil && count == 1
	}, 5*time.Second, 20*time.Millisecond)
}

// TestTestAudioSpeechChannelUpstreamError verifies upstream failures surface
// the HTTP status and the upstream error message.
func TestTestAudioSpeechChannelUpstreamError(t *testing.T) {
	setupAudioTestLogDB(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"deck busy"}`))
	}))
	defer srv.Close()

	channel := &model.Channel{
		Id:      903,
		Type:    channeltype.OpenAICompatible,
		Name:    "TTS-STUB-FAIL",
		Key:     "stub-key",
		BaseURL: strPtr(srv.URL),
		Models:  "kokoro-tts",
		Config:  `{"supported_endpoints":["audio_speech"],"local_model":true}`,
	}

	_, err, openaiErr := testAudioSpeechChannel(context.Background(), channel, "")
	require.Error(t, err)
	require.Nil(t, openaiErr)
	require.Contains(t, err.Error(), "503")
	require.Contains(t, err.Error(), "deck busy")
}

// TestTestAudioTranscriptionChannel runs the ASR probe against a stub upstream
// that validates the multipart wire format (model field + WAV payload).
func TestTestAudioTranscriptionChannel(t *testing.T) {
	setupAudioTestLogDB(t)

	var mu sync.Mutex
	var gotPath, gotAuth string
	var gotModelField, gotFileHeader string
	var gotWAV []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotModelField = r.FormValue("model")
		files := r.MultipartForm.File["file"]
		if len(files) != 1 {
			t.Errorf("expected 1 file part, got %d", len(files))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotFileHeader = files[0].Filename
		f, err := files[0].Open()
		if err != nil {
			t.Errorf("open file part: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotWAV, _ = io.ReadAll(f)
		_ = f.Close()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"","language":"zh"}`))
	}))
	defer srv.Close()

	channel := &model.Channel{
		Id:      902,
		Type:    channeltype.OpenAICompatible,
		Name:    "ASR-STUB",
		Key:     "stub-key",
		BaseURL: strPtr(srv.URL),
		Models:  "audio8-asr,asr,whisper-1",
		Config:  `{"supported_endpoints":["audio_transcription"],"local_model":true,"relay_timeout_sec":900}`,
	}

	// Empty model name -> first configured model is probed.
	msg, err, openaiErr := testAudioTranscriptionChannel(context.Background(), channel, "")
	require.NoError(t, err)
	require.Nil(t, openaiErr)
	require.Contains(t, msg, "audio_transcription ok")
	mu.Lock()
	gotPathSnap, gotAuthSnap, gotModelFieldSnap, gotFileHeaderSnap, gotWAVSnap := gotPath, gotAuth, gotModelField, gotFileHeader, gotWAV
	mu.Unlock()
	require.Equal(t, "/v1/audio/transcriptions", gotPathSnap)
	require.Equal(t, "Bearer stub-key", gotAuthSnap)
	require.Equal(t, "audio8-asr", gotModelFieldSnap)
	require.Equal(t, "test.wav", gotFileHeaderSnap)
	require.True(t, bytes.HasPrefix(gotWAVSnap, []byte("RIFF")))
	require.Equal(t, 44+16000, len(gotWAVSnap)) // 0.5s of 16kHz mono 16-bit silence
}
