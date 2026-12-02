package controller

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	managedReservationVerifiedKey = "managed_reservation_verified"
	maxManagedVisionImages        = 8
	maxManagedImageRefCount       = 4
	maxManagedImageDecodedBytes   = 4 * 1024 * 1024
	managedVisionTokensPerImage   = 4096
)

var (
	inlineImageDataURIPattern       = regexp.MustCompile(`^data:image/(png|jpeg|jpg|webp|gif);base64,[A-Za-z0-9+/=]+$`)
	allowedManagedImageTopLevelKeys = map[string]struct{}{
		"model":           {},
		"prompt":          {},
		"n":               {},
		"size":            {},
		"response_format": {},
		"quality":         {},
		"style":           {},
		"user":            {},
		"image":           {},
	}
)

// Called before any upstream request. An unregistered token keeps its original
// behavior; once root binds it to managed billing, every call needs a permit.
func enforceManagedReservation(c *gin.Context) error {
	if c.GetBool(managedReservationVerifiedKey) {
		return nil
	}
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	managed, err := model.RequiresManagedReservation(tokenID)
	if err != nil {
		return err
	}
	if !managed {
		c.Set(managedReservationVerifiedKey, true)
		return nil
	}

	nonce := c.GetString(common.ClientRequestIdKey)
	path := c.Request.URL.Path
	if c.Request.Method != http.MethodPost || (path != "/v1/chat/completions" && path != "/v1/images/generations") || c.Request.URL.RawQuery != "" || !common.IsValidClientRequestId(nonce) {
		return fmt.Errorf("managed request requires its original bounded permit")
	}
	var permit model.ManagedReservation
	if err := model.DB.Where("nonce = ? AND token_id = ? AND consumed = ? AND expires_at > ?", nonce, tokenID, false, time.Now().Unix()).First(&permit).Error; err != nil {
		return fmt.Errorf("managed permit unavailable")
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return err
	}
	reader, err := storage.NewReader()
	if err != nil {
		return err
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, 32*1024*1024+1))
	if err != nil || len(raw) > 32*1024*1024 {
		return fmt.Errorf("managed body exceeds bound")
	}
	digest := sha256.Sum256(raw)
	if hex.EncodeToString(digest[:]) != permit.BodySHA256 {
		return fmt.Errorf("managed body differs from original permit")
	}
	var body map[string]any
	if common.Unmarshal(raw, &body) != nil {
		return fmt.Errorf("invalid managed body")
	}

	permitPath := permit.RequestPath
	if permitPath == "" {
		permitPath = "/v1/chat/completions"
	}
	if permitPath != path {
		return fmt.Errorf("managed permit path mismatch")
	}

	switch path {
	case "/v1/chat/completions":
		if permit.Kind != "" && permit.Kind != "text" {
			return fmt.Errorf("managed permit kind mismatch")
		}
		imageCount, unsupported := inspectManagedChatInput(body)
		messages, _ := body["messages"].([]any)
		input := len(raw) + 256 + len(messages)*64 + imageCount*managedVisionTokensPerImage
		output, ok := body["max_tokens"].(float64)
		completion, hasCompletion := body["max_completion_tokens"].(float64)
		if ok && hasCompletion {
			return fmt.Errorf("ambiguous managed output limit")
		}
		if hasCompletion {
			output = completion
			ok = true
		}
		countChoices := 1.0
		if n, exists := body["n"]; exists {
			var valid bool
			countChoices, valid = n.(float64)
			if !valid {
				return fmt.Errorf("invalid choice count")
			}
		}
		if body["model"] != permit.Model || input > permit.InputTokens || !ok || output < 1 || math.Trunc(output) != output || countChoices < 1 || math.Trunc(countChoices) != countChoices || output*countChoices > float64(permit.OutputTokens) || unsupported {
			return fmt.Errorf("managed request exceeds bounded text permit")
		}
		quote, err := managedTextReservation(permit.Model, tokenID, permit.InputTokens, permit.OutputTokens)
		if err != nil {
			return err
		}
		if quote["native_quota"].(int) > permit.NativeQuota {
			return fmt.Errorf("provider price increased; obtain a new reservation")
		}
	case "/v1/images/generations":
		if permit.Kind != "image" {
			return fmt.Errorf("managed permit kind mismatch")
		}
		imageCount := 1.0
		if n, exists := body["n"]; exists {
			var valid bool
			imageCount, valid = n.(float64)
			if !valid {
				return fmt.Errorf("invalid image count")
			}
		}
		if body["model"] != permit.Model || imageCount < 1 || imageCount > 16 || math.Trunc(imageCount) != imageCount || int(imageCount) > permit.ImageCount || permit.ImageCount < 1 {
			return fmt.Errorf("managed request exceeds bounded image permit")
		}
		if err := validateManagedImageBody(body); err != nil {
			return err
		}
		quote, err := managedImageReservation(permit.Model, tokenID, permit.ImageCount)
		if err != nil {
			return err
		}
		if quote["native_quota"].(int) > permit.NativeQuota {
			return fmt.Errorf("provider price increased; obtain a new reservation")
		}
	default:
		return fmt.Errorf("managed request requires its original bounded permit")
	}

	result := model.DB.Model(&model.ManagedReservation{}).Where("nonce = ? AND consumed = ? AND expires_at > ?", nonce, false, time.Now().Unix()).Update("consumed", true)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("managed permit already consumed")
	}
	c.Set(managedReservationVerifiedKey, true)
	return nil
}

func unsupportedManagedInput(value any) bool {
	body, ok := value.(map[string]any)
	if !ok {
		return true
	}
	_, unsupported := inspectManagedChatInput(body)
	return unsupported
}

func inspectManagedChatInput(body map[string]any) (int, bool) {
	if body == nil {
		return 0, true
	}
	for _, key := range []string{"web_search_options", "google_search", "audio"} {
		if _, exists := body[key]; exists {
			return 0, true
		}
	}
	if modalities, exists := body["modalities"]; exists {
		list, ok := modalities.([]any)
		if !ok || len(list) != 1 || list[0] != "text" {
			return 0, true
		}
	}
	if tools, exists := body["tools"]; exists {
		list, ok := tools.([]any)
		if !ok {
			return 0, true
		}
		for _, tool := range list {
			row, ok := tool.(map[string]any)
			if !ok || row["type"] != "function" {
				return 0, true
			}
		}
	}
	messages, ok := body["messages"].([]any)
	if !ok {
		return 0, true
	}
	imageCount := 0
	for _, message := range messages {
		row, ok := message.(map[string]any)
		if !ok {
			return 0, true
		}
		if _, exists := row["audio"]; exists {
			return 0, true
		}
		if parts, ok := row["content"].([]any); ok {
			for _, part := range parts {
				value, ok := part.(map[string]any)
				if !ok {
					return 0, true
				}
				switch value["type"] {
				case "text":
					continue
				case "image_url":
					imgObj, ok := value["image_url"].(map[string]any)
					if !ok {
						return 0, true
					}
					rawURL, ok := imgObj["url"].(string)
					if !ok || !isValidBoundedInlineImage(rawURL) {
						return 0, true
					}
					imageCount++
					if imageCount > maxManagedVisionImages {
						return 0, true
					}
				default:
					return 0, true
				}
			}
		}
	}
	return imageCount, false
}

func isValidBoundedInlineImage(rawURL string) bool {
	if !inlineImageDataURIPattern.MatchString(rawURL) {
		return false
	}
	idx := strings.Index(rawURL, ";base64,")
	if idx < 0 {
		return false
	}
	payload := rawURL[idx+len(";base64,"):]
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	return len(decoded) <= maxManagedImageDecodedBytes
}

func validateManagedImageBody(body map[string]any) error {
	if body == nil {
		return fmt.Errorf("invalid managed body")
	}
	for key := range body {
		if _, allowed := allowedManagedImageTopLevelKeys[key]; !allowed {
			return fmt.Errorf("unsupported parameter %q for managed image generation", key)
		}
	}
	if imgVal, exists := body["image"]; exists {
		switch typed := imgVal.(type) {
		case string:
			if !isValidBoundedInlineImage(typed) {
				return fmt.Errorf("invalid or external image reference is not permitted for managed image generation")
			}
		case []any:
			if len(typed) < 1 || len(typed) > maxManagedImageRefCount {
				return fmt.Errorf("managed image reference count must be between 1 and %d", maxManagedImageRefCount)
			}
			for _, item := range typed {
				s, ok := item.(string)
				if !ok || !isValidBoundedInlineImage(s) {
					return fmt.Errorf("invalid or external image reference is not permitted for managed image generation")
				}
			}
		default:
			return fmt.Errorf("invalid or external image reference is not permitted for managed image generation")
		}
	}
	return nil
}
