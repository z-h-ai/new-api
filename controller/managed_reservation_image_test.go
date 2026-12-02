package controller

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupManagedImageTestEnv(t *testing.T) (*model.User, *model.Token) {
	t.Helper()
	previous := config.GlobalConfig.ExportAllConfigs()
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(previous)) })
	db := modelManagementDB(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.ManagedReservation{}))
	user := model.User{Username: "img-permit-user", Group: "default", Quota: 100000, AffCode: "img-aff"}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{
		UserId:                     user.Id,
		Key:                        "img-permit-key",
		Status:                     common.TokenStatusEnabled,
		RemainQuota:                100000,
		ManagedReservationRequired: true,
	}
	require.NoError(t, db.Create(&token).Error)
	require.NoError(t, model.UpdateOption("ModelPrice", `{"seedream-5":0.04,"zero-img":0}`))
	require.NoError(t, model.UpdateOption("billing_setting.billing_expr", `{"vision-model":"p*0.8+c*2.8"}`))
	require.NoError(t, model.UpdateOption("billing_setting.billing_mode", `{"vision-model":"tiered_expr"}`))
	return &user, &token
}

func TestManagedImageReservationQuote(t *testing.T) {
	_, token := setupManagedImageTestEnv(t)

	// Success via managedImageReservation
	quote, err := managedImageReservation("seedream-5", token.Id, 2)
	require.NoError(t, err)
	require.Equal(t, "image", quote["kind"])
	require.Equal(t, 2, quote["image_count"])
	require.Equal(t, 0, quote["input_tokens"])
	require.Equal(t, 0, quote["max_output_tokens"])
	require.Equal(t, "seedream-5", quote["billing_model"])
	require.NotEmpty(t, quote["expression_hash"])
	require.Greater(t, quote["native_quota"].(int), 0)

	// Missing ModelPrice
	_, err = managedImageReservation("unknown-image-model", token.Id, 1)
	require.ErrorContains(t, err, "model price cannot be safely bounded")

	// Zero ModelPrice
	_, err = managedImageReservation("zero-img", token.Id, 1)
	require.ErrorContains(t, err, "model price cannot be safely bounded")

	// Invalid image_count
	_, err = managedImageReservation("seedream-5", token.Id, 0)
	require.Error(t, err)
	_, err = managedImageReservation("seedream-5", token.Id, 17)
	require.Error(t, err)

	// HTTP handler QuoteManagedTextReservation with kind=image
	bodyHash := hex.EncodeToString(sha256.New().Sum(nil))
	validHash := fmt.Sprintf("%064x", 1)
	_ = bodyHash
	reqPayload := fmt.Sprintf(`{"nonce":"%032x","body_sha256":"%s","kind":"image","model":"seedream-5","token_id":%d,"image_count":3}`, 101, validHash, token.Id)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/option/model_pricing/reserve_quote", strings.NewReader(reqPayload))
	c.Request.Header.Set("Content-Type", "application/json")
	QuoteManagedTextReservation(c)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Success)
	require.Equal(t, "image", resp.Data["kind"])
	require.Equal(t, float64(3), resp.Data["image_count"])

	var stored model.ManagedReservation
	require.NoError(t, model.DB.Where("nonce = ?", fmt.Sprintf("%032x", 101)).First(&stored).Error)
	require.Equal(t, "image", stored.Kind)
	require.Equal(t, 3, stored.ImageCount)
	require.Equal(t, "/v1/images/generations", stored.RequestPath)

	// HTTP handler rejects invalid image_count
	badPayload := fmt.Sprintf(`{"nonce":"%032x","body_sha256":"%s","kind":"image","model":"seedream-5","token_id":%d,"image_count":0}`, 102, validHash, token.Id)
	recBad := httptest.NewRecorder()
	cBad, _ := gin.CreateTestContext(recBad)
	cBad.Request = httptest.NewRequest(http.MethodPost, "/api/option/model_pricing/reserve_quote", strings.NewReader(badPayload))
	QuoteManagedTextReservation(cBad)
	require.Equal(t, http.StatusBadRequest, recBad.Code)
}

func TestManagedImageGenerationGuardAndPluginEndpoint(t *testing.T) {
	_, token := setupManagedImageTestEnv(t)

	issueImagePermit := func(i int, rawBody string, imageCount int) string {
		nonce := fmt.Sprintf("%032x", i)
		hash := sha256.Sum256([]byte(rawBody))
		quote, err := managedImageReservation("seedream-5", token.Id, imageCount)
		require.NoError(t, err)
		require.NoError(t, model.DB.Create(&model.ManagedReservation{
			Nonce:       nonce,
			TokenID:     token.Id,
			Kind:        "image",
			RequestPath: "/v1/images/generations",
			Model:       "seedream-5",
			BodySHA256:  hex.EncodeToString(hash[:]),
			ImageCount:  imageCount,
			NativeQuota: quote["native_quota"].(int),
			ExpiresAt:   time.Now().Add(time.Minute).Unix(),
		}).Error)
		return nonce
	}

	checkImage := func(nonce, rawBody string) error {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(rawBody))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
		c.Set(common.ClientRequestIdKey, nonce)
		defer common.CleanupBodyStorage(c)
		return enforceManagedReservation(c)
	}

	// Valid image generation request
	rawOK := `{"model":"seedream-5","prompt":"a cat","n":2}`
	nonceOK := issueImagePermit(201, rawOK, 2)
	require.NoError(t, checkImage(nonceOK, rawOK))
	// Second consumption rejected
	require.Error(t, checkImage(nonceOK, rawOK))

	// n exceeds permit.ImageCount
	rawExceed := `{"model":"seedream-5","prompt":"a cat","n":3}`
	nonceExceed := issueImagePermit(202, rawExceed, 2)
	require.Error(t, checkImage(nonceExceed, rawExceed))

	// External URL reference image rejected
	rawExtRef := `{"model":"seedream-5","prompt":"edit","image":"https://evil.example/ref.png"}`
	nonceExtRef := issueImagePermit(203, rawExtRef, 1)
	require.ErrorContains(t, checkImage(nonceExtRef, rawExtRef), "external image reference")

	// Inline data URI reference image allowed
	smallPNG := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("fakepng"))
	rawInlineRef := fmt.Sprintf(`{"model":"seedream-5","prompt":"edit","images":["%s"]}`, smallPNG)
	nonceInlineRef := issueImagePermit(204, rawInlineRef, 1)
	require.NoError(t, checkImage(nonceInlineRef, rawInlineRef))

	// Price increase rejected
	rawPrice := `{"model":"seedream-5","prompt":"a dog","n":1}`
	noncePrice := issueImagePermit(205, rawPrice, 1)
	require.NoError(t, model.UpdateOption("ModelPrice", `{"seedream-5":0.08}`))
	require.ErrorContains(t, checkImage(noncePrice, rawPrice), "provider price increased")
	require.NoError(t, model.UpdateOption("ModelPrice", `{"seedream-5":0.04}`))

	// RelayTaskPluginEndpoint guard rejects missing permit with 403 and does not call fallback
	recFail := httptest.NewRecorder()
	cFail, _ := gin.CreateTestContext(recFail)
	cFail.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(rawOK))
	common.SetContextKey(cFail, constant.ContextKeyTokenId, token.Id)
	fallbackCalled := false
	RelayTaskPluginEndpoint(cFail, func(c *gin.Context) { fallbackCalled = true })
	require.Equal(t, http.StatusForbidden, recFail.Code)
	require.False(t, fallbackCalled)

	// RelayTaskPluginEndpoint guard passes with valid permit and avoids double consumption in fallback
	noncePlugin := issueImagePermit(206, rawOK, 2)
	recPass := httptest.NewRecorder()
	cPass, _ := gin.CreateTestContext(recPass)
	cPass.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(rawOK))
	cPass.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(cPass, constant.ContextKeyTokenId, token.Id)
	cPass.Set(common.ClientRequestIdKey, noncePlugin)
	defer common.CleanupBodyStorage(cPass)
	var secondGuardErr error
	RelayTaskPluginEndpoint(cPass, func(c *gin.Context) {
		fallbackCalled = true
		secondGuardErr = enforceManagedReservation(c)
	})
	require.True(t, fallbackCalled)
	require.NoError(t, secondGuardErr)
}

func TestManagedChatMultimodalVisionGuard(t *testing.T) {
	_, token := setupManagedImageTestEnv(t)

	issueChatPermit := func(i int, rawBody string, input, output int) string {
		nonce := fmt.Sprintf("%032x", i)
		hash := sha256.Sum256([]byte(rawBody))
		quote, err := managedTextReservation("vision-model", token.Id, input, output)
		require.NoError(t, err)
		require.NoError(t, model.DB.Create(&model.ManagedReservation{
			Nonce:        nonce,
			TokenID:      token.Id,
			Kind:         "text",
			RequestPath:  "/v1/chat/completions",
			Model:        "vision-model",
			BodySHA256:   hex.EncodeToString(hash[:]),
			InputTokens:  input,
			OutputTokens: output,
			NativeQuota:  quote["native_quota"].(int),
			ExpiresAt:    time.Now().Add(time.Minute).Unix(),
		}).Error)
		return nonce
	}

	checkChat := func(nonce, rawBody string) error {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(rawBody))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
		c.Set(common.ClientRequestIdKey, nonce)
		defer common.CleanupBodyStorage(c)
		return enforceManagedReservation(c)
	}

	smallDataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("pngbytes"))
	rawVisionOK := fmt.Sprintf(`{"model":"vision-model","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"%s"}}]}]}`, smallDataURI)

	// Fails if input_tokens does not cover +4096 per image
	nonceSmall := issueChatPermit(301, rawVisionOK, 1000, 16)
	require.Error(t, checkChat(nonceSmall, rawVisionOK))

	// Succeeds when input_tokens covers len(raw) + 256 + 64 + 4096
	nonceOK := issueChatPermit(302, rawVisionOK, 6000, 16)
	require.NoError(t, checkChat(nonceOK, rawVisionOK))

	// Rejects external http(s) image URL
	rawExt := `{"model":"vision-model","max_tokens":16,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`
	nonceExt := issueChatPermit(303, rawExt, 10000, 16)
	require.Error(t, checkChat(nonceExt, rawExt))

	// Rejects more than 8 images
	var parts []string
	for i := 0; i < 9; i++ {
		parts = append(parts, fmt.Sprintf(`{"type":"image_url","image_url":{"url":"%s"}}`, smallDataURI))
	}
	rawTooMany := fmt.Sprintf(`{"model":"vision-model","max_tokens":16,"messages":[{"role":"user","content":[%s]}]}`, strings.Join(parts, ","))
	nonceTooMany := issueChatPermit(304, rawTooMany, 100000, 16)
	require.Error(t, checkChat(nonceTooMany, rawTooMany))
}
