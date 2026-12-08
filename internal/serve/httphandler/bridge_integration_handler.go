package httphandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/stellar/go-stellar-sdk/support/render/httpjson"

	"github.com/stellar/stellar-disbursement-platform-backend/internal/bridge"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/data"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/sdpcontext"
	ctxHelper "github.com/stellar/stellar-disbursement-platform-backend/internal/serve/auth"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/serve/httperror"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/engine/signing"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/utils"
	"github.com/stellar/stellar-disbursement-platform-backend/stellar-auth/pkg/auth"
)

// BridgeIntegrationHandler handles Bridge integration endpoints.
type BridgeIntegrationHandler struct {
	BridgeService               bridge.ServiceInterface
	AuthManager                 auth.AuthManager
	Models                      *data.Models
	DistributionAccountResolver signing.DistributionAccountResolver
}

// Get handles GET /bridge-integration
func (h BridgeIntegrationHandler) Get(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if h.BridgeService == nil {
		response := bridge.BridgeIntegrationInfo{
			Status: data.BridgeIntegrationStatusNotEnabled,
		}
		httpjson.RenderStatus(w, http.StatusOK, response, httpjson.JSON)
		return
	}

	bridgeInfo, err := h.BridgeService.GetBridgeIntegration(ctx)
	if err != nil {
		httperror.InternalError(ctx, "Failed to get Bridge integration status", err, nil).Render(w)
		return
	}

	httpjson.RenderStatus(w, http.StatusOK, bridgeInfo, httpjson.JSON)
}

// PatchRequest represents the request to opt into Bridge integration
type PatchRequest struct {
	Status     data.BridgeIntegrationStatus `json:"status"`
	Email      string                       `json:"email,omitempty"`
	FullName   string                       `json:"full_name,omitempty"`
	KYCType    bridge.CustomerType          `json:"kyc_type,omitempty"`
	CustomerID string                       `json:"customer_id,omitempty"`
}

var validPatchStatuses = []data.BridgeIntegrationStatus{
	data.BridgeIntegrationStatusOptedIn,
	data.BridgeIntegrationStatusReadyForDeposit,
}

// Validate validates the opt-in request and returns an error if validation fails.
func (r PatchRequest) Validate() error {
	if !slices.Contains(validPatchStatuses, r.Status) {
		return fmt.Errorf("invalid status %s, must be one of %v", r.Status, validPatchStatuses)
	}

	if r.Status != data.BridgeIntegrationStatusOptedIn {
		return nil
	}

	// Validate customer_id if provided (for direct onboarding)
	if r.CustomerID != "" {
		if strings.TrimSpace(r.CustomerID) == "" {
			return fmt.Errorf("customer_id cannot be empty or whitespace only")
		}
	}

	// Standard onboarding validation (when customer_id is not provided)
	if r.Email != "" {
		if err := utils.ValidateEmail(r.Email); err != nil {
			return fmt.Errorf("invalid email: %w", err)
		}
	}

	if r.FullName != "" && strings.TrimSpace(r.FullName) == "" {
		return fmt.Errorf("full_name cannot be empty or whitespace only")
	}

	if r.KYCType != "" {
		if err := r.KYCType.Validate(); err != nil {
			return fmt.Errorf("invalid kyc_type: %w", err)
		}
	}

	return nil
}

// Patch handles PATCH /bridge-integration
func (h BridgeIntegrationHandler) Patch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Check if Bridge service is enabled
	if h.BridgeService == nil {
		httperror.BadRequest("Bridge integration is not enabled", nil, nil).Render(w)
		return
	}

	// Parse request
	var patchRequest PatchRequest
	err := json.NewDecoder(r.Body).Decode(&patchRequest)
	if err != nil {
		httperror.BadRequest("Invalid request body", err, nil).Render(w)
		return
	}

	if err = patchRequest.Validate(); err != nil {
		extras := map[string]interface{}{"validation_error": err.Error()}
		httperror.BadRequest("Invalid request", err, extras).Render(w)
		return
	}

	// Get user from context
	user, err := ctxHelper.GetUserFromContext(ctx, h.AuthManager)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			httperror.Unauthorized("", err, nil).Render(w)
			return
		}
		httperror.InternalError(ctx, "Cannot retrieve user from context", err, nil).Render(w)
		return
	}

	switch patchRequest.Status {
	case data.BridgeIntegrationStatusOptedIn:
		h.optInToBridge(ctx, user, patchRequest, w)
	case data.BridgeIntegrationStatusReadyForDeposit:
		// A virtual account already exists, ensure it is pointing at the current default distribution account.
		integration, getErr := h.Models.BridgeIntegration.Get(ctx)
		if getErr == nil && integration.CustomerID != nil && integration.VirtualAccountID != nil {
			h.redirectVirtualAccount(ctx, integration, w)
			return
		}
		h.createVirtualAccount(ctx, user.ID, w)
	default:
		httperror.BadRequest(fmt.Sprintf("Invalid status for PATCH request: %s", patchRequest.Status), nil, nil).Render(w)
	}
}

// optInToBridge handles the opt-in process for Bridge integration.
func (h BridgeIntegrationHandler) optInToBridge(ctx context.Context, user *auth.User, patchRequest PatchRequest, w http.ResponseWriter) {
	if patchRequest.CustomerID != "" {
		h.optInForExistingCustomer(ctx, user.ID, patchRequest.CustomerID, w)
		return
	}

	h.optInWithKYCLinks(ctx, user, patchRequest, w)
}

// optInForExistingCustomer handles direct onboarding with provided customer ID.
func (h BridgeIntegrationHandler) optInForExistingCustomer(ctx context.Context, userID, customerID string, w http.ResponseWriter) {
	bridgeInfo, err := h.BridgeService.OptInForExistingCustomer(ctx, customerID, userID)
	if err != nil {
		var bridgeError bridge.BridgeErrorResponse
		switch {
		case errors.Is(err, bridge.ErrBridgeAlreadyOptedIn):
			httperror.BadRequest("Your organization has already opted into Bridge integration", nil, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeInvalidCustomerID):
			httperror.BadRequest("The provided customer_id is invalid", err, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeCustomerNotActive):
			httperror.BadRequest("The provided customer_id is not active", err, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeCustomerAlreadyBound):
			httperror.Conflict("The provided customer_id is already linked to another organization", err, nil).Render(w)
			return
		case errors.As(err, &bridgeError):
			extras := bridgeErrorToExtras(bridgeError)
			httperror.BadRequest("Direct opt-in to Bridge integration failed", err, extras).Render(w)
			return
		}
		// For other errors, treat as internal server error
		httperror.InternalError(ctx, "Failed to opt into Bridge integration", err, nil).Render(w)
		return
	}

	httpjson.RenderStatus(w, http.StatusOK, bridgeInfo, httpjson.JSON)
}

// optInWithKYCLinks handles standard onboarding flow with KYC Link creation.
func (h BridgeIntegrationHandler) optInWithKYCLinks(ctx context.Context, user *auth.User, patchRequest PatchRequest, w http.ResponseWriter) {
	// Use provided email/fullName or default to user info
	email := patchRequest.Email
	if email == "" {
		email = user.Email
	}

	fullName := patchRequest.FullName
	if fullName == "" {
		firstName := strings.TrimSpace(user.FirstName)
		lastName := strings.TrimSpace(user.LastName)
		fullName = fmt.Sprintf("%s %s", firstName, lastName)
	}

	var kycType bridge.CustomerType
	switch strings.ToLower(string(patchRequest.KYCType)) {
	case string(bridge.CustomerTypeIndividual):
		kycType = bridge.CustomerTypeIndividual
	case string(bridge.CustomerTypeBusiness):
		kycType = bridge.CustomerTypeBusiness
	default:
		kycType = bridge.CustomerTypeBusiness
	}

	// Resolve Redirect URI
	redirectURL, err := resolveRedirectURL(ctx)
	if err != nil {
		httperror.InternalError(ctx, "Failed to resolve redirect URL", err, nil).Render(w)
		return
	}

	// Opt into Bridge integration
	bridgeInfo, err := h.BridgeService.OptInToBridge(ctx, bridge.OptInOptions{
		UserID:      user.ID,
		Email:       email,
		FullName:    fullName,
		KYCType:     kycType,
		RedirectURL: redirectURL.String(),
	})
	if err != nil {
		var bridgeError bridge.BridgeErrorResponse
		switch {
		case errors.Is(err, bridge.ErrBridgeUSDCTrustlineRequired):
			httperror.BadRequest("Cannot opt into Bridge integration: distribution account must have a USDC trustline", err, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeAlreadyOptedIn):
			httperror.BadRequest("Your organization has already opted into Bridge integration", nil, nil).Render(w)
			return
		case errors.As(err, &bridgeError):
			extras := bridgeErrorToExtras(bridgeError)
			httperror.BadRequest("Opt-in to Bridge integration failed", err, extras).Render(w)
			return
		}
		// For other errors, treat as internal server error
		httperror.InternalError(ctx, "Failed to opt into Bridge integration", err, nil).Render(w)
		return
	}

	httpjson.RenderStatus(w, http.StatusOK, bridgeInfo, httpjson.JSON)
}

// resolveRedirectURL resolves the redirect URL for the Bridge integration based on the tenant's SDP UI Base URL.
func resolveRedirectURL(ctx context.Context) (*url.URL, error) {
	t, err := sdpcontext.GetTenantFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting tenant from context: %w", err)
	}
	if t.SDPUIBaseURL == nil || *t.SDPUIBaseURL == "" {
		return nil, fmt.Errorf("tenant SDP UI Base URL is not set")
	}
	redirectURL, err := url.Parse(*t.SDPUIBaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant SDP UI Base URL: %w", err)
	}
	redirectURL.Path = path.Join(redirectURL.Path, "distribution-account")
	return redirectURL, nil
}

// createVirtualAccount creates a virtual account for the user in the Bridge integration.
func (h BridgeIntegrationHandler) createVirtualAccount(ctx context.Context, userID string, w http.ResponseWriter) {
	distributionAccount, err := h.DistributionAccountResolver.DistributionAccountFromContext(ctx)
	if err != nil {
		httperror.InternalError(ctx, "Failed to get distribution account", err, nil).Render(w)
		return
	}

	// Create virtual account
	bridgeInfo, err := h.BridgeService.CreateVirtualAccount(ctx, userID, distributionAccount.Address)
	if err != nil {
		// Check for specific Bridge service errors first
		var bridgeError bridge.BridgeErrorResponse
		switch {
		case errors.As(err, &bridgeError):
			extras := bridgeErrorToExtras(bridgeError)
			httperror.BadRequest("Virtual account creation failed", err, extras).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeNotOptedIn):
			httperror.BadRequest("Organization must opt into Bridge integration before creating a virtual account", nil, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeVirtualAccountAlreadyExists):
			httperror.BadRequest("Virtual account already exists for this organization", nil, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeCustomerNotActive):
			httperror.BadRequest("Cannot create virtual account: associated customer is not active", nil, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeKYCNotApproved):
			httperror.BadRequest("KYC verification must be approved before creating a virtual account", nil, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeTOSNotAccepted):
			httperror.BadRequest("Terms of service must be accepted before creating a virtual account", nil, nil).Render(w)
			return
		case errors.Is(err, bridge.ErrBridgeKYCRejected):
			httperror.BadRequest("Cannot create virtual account because KYC verification was rejected", nil, nil).Render(w)
			return
		}

		// For other errors, treat as internal server error
		httperror.InternalError(ctx, "Failed to create virtual account", err, nil).Render(w)
		return
	}

	httpjson.RenderStatus(w, http.StatusOK, bridgeInfo, httpjson.JSON)
}

// redirectVirtualAccount points the tenant's existing virtual account at its default distribution account.
func (h BridgeIntegrationHandler) redirectVirtualAccount(ctx context.Context, integration *data.BridgeIntegration, w http.ResponseWriter) {
	distributionAccount, err := h.DistributionAccountResolver.DistributionAccountFromContext(ctx)
	if err != nil {
		httperror.InternalError(ctx, "Failed to get distribution account", err, nil).Render(w)
		return
	}

	err = h.BridgeService.RedirectVirtualAccount(ctx, *integration.CustomerID, *integration.VirtualAccountID, distributionAccount)
	if err != nil {
		if errors.Is(err, bridge.ErrBridgeUSDCTrustlineRequired) {
			httperror.BadRequest("Cannot link the virtual account to the default distribution account: it needs a USDC trustline", err, nil).Render(w)
			return
		}
		httperror.InternalError(ctx, "Failed to link the virtual account to the default distribution account. Please try again.", err, nil).Render(w)
		return
	}

	bridgeInfo, err := h.BridgeService.GetBridgeIntegration(ctx)
	if err != nil {
		httperror.InternalError(ctx, "Failed to get Bridge integration status", err, nil).Render(w)
		return
	}

	httpjson.RenderStatus(w, http.StatusOK, bridgeInfo, httpjson.JSON)
}

func bridgeErrorToExtras(bridgeError bridge.BridgeErrorResponse) map[string]interface{} {
	extras := map[string]interface{}{
		"bridge_error_code": bridgeError.Code,
		"bridge_error_type": bridgeError.Type,
	}
	if bridgeError.Message != "" {
		extras["bridge_error_message"] = bridgeError.Message
	}
	if bridgeError.Details != "" {
		extras["bridge_error_details"] = bridgeError.Details
	}
	if bridgeError.Source.Location != "" {
		extras["bridge_error_source_location"] = bridgeError.Source.Location
	}
	if len(bridgeError.Source.Key) > 0 {
		extras["bridge_error_source_key"] = bridgeError.Source.Key
	}
	return extras
}
