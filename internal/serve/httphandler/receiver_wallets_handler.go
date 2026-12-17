package httphandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/support/render/httpjson"

	"github.com/stellar/stellar-disbursement-platform-backend/db"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/crashtracker"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/data"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/sdpcontext"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/serve/httperror"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/serve/validators"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/utils"
	"github.com/stellar/stellar-disbursement-platform-backend/pkg/schema"
	"github.com/stellar/stellar-disbursement-platform-backend/stellar-auth/pkg/auth"
)

type RetryInvitationMessageResponse struct {
	ID               string     `json:"id"`
	ReceiverID       string     `json:"receiver_id"`
	WalletID         string     `json:"wallet_id"`
	CreatedAt        time.Time  `json:"created_at"`
	InvitationSentAt *time.Time `json:"invitation_sent_at"`
}

type ReceiverWalletsHandler struct {
	Models             *data.Models
	CrashTrackerClient crashtracker.CrashTrackerClient
	AuthManager        auth.AuthManager
}

// ensureReceiverWalletActionAllowed gates the endpoints that address a receiver through one of their
// wallets, looking the receiver up so the check runs through the same gate as every other receiver
// write. notFoundMsg is the endpoint's own 404 message: absent and out-of-scope must render
// identically, or the difference between them is an existence oracle.
func (h ReceiverWalletsHandler) ensureReceiverWalletActionAllowed(ctx context.Context, receiverWalletID, notFoundMsg string) *httperror.HTTPError {
	receiverWallet, err := h.Models.ReceiverWallet.GetByID(ctx, h.Models.DBConnectionPool, receiverWalletID)
	if err != nil {
		if errors.Is(err, data.ErrRecordNotFound) {
			return httperror.NotFound(notFoundMsg, err, nil)
		}
		return httperror.InternalError(ctx, "Cannot get receiver wallet", fmt.Errorf("getting receiver wallet %s: %w", receiverWalletID, err), nil)
	}

	scopeErr := ensureReceiverActionAllowed(ctx, h.AuthManager, h.Models, h.Models.DBConnectionPool, receiverWallet.Receiver.ID,
		data.FinancialControllerUserRole, data.InitiatorUserRole)
	if scopeErr != nil && scopeErr.StatusCode == http.StatusNotFound {
		return httperror.NotFound(notFoundMsg, nil, nil)
	}

	return scopeErr
}

func (h ReceiverWalletsHandler) RetryInvitation(rw http.ResponseWriter, req *http.Request) {
	ctx := req.Context()

	receiverWalletID := chi.URLParam(req, "receiver_wallet_id")

	// Resolve the receiver before retrying: RetryInvitationMessage mutates and returns in one
	// statement, so the scope check has to happen first.
	if scopeErr := h.ensureReceiverWalletActionAllowed(ctx, receiverWalletID, ""); scopeErr != nil {
		scopeErr.Render(rw)
		return
	}

	receiverWallet, err := h.Models.ReceiverWallet.RetryInvitationMessage(ctx, h.Models.DBConnectionPool, receiverWalletID)
	if err != nil {
		if errors.Is(err, data.ErrRecordNotFound) {
			httperror.NotFound("", err, nil).Render(rw)
			return
		}

		if errors.Is(err, sdpcontext.ErrTenantNotFoundInContext) {
			httperror.Forbidden("", err, nil).Render(rw)
			return
		}

		err = fmt.Errorf("retrying invitation: %w", err)
		httperror.InternalError(ctx, "", err, nil).Render(rw)
		return
	}

	response := RetryInvitationMessageResponse{
		ID:               receiverWallet.ID,
		ReceiverID:       receiverWallet.Receiver.ID,
		WalletID:         receiverWallet.Wallet.ID,
		CreatedAt:        receiverWallet.CreatedAt,
		InvitationSentAt: receiverWallet.InvitationSentAt,
	}

	httpjson.RenderStatus(rw, http.StatusOK, response, httpjson.JSON)
}

type PatchReceiverWalletStatusRequest struct {
	Status string `json:"status"`
}

var ErrUnsupportedStatusTransition = errors.New("invalid target status")

// PatchReceiverWalletStatus updates a receiver wallet’s status.
func (h ReceiverWalletsHandler) PatchReceiverWalletStatus(rw http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	receiverWalletID := chi.URLParam(req, "receiver_wallet_id")
	if strings.TrimSpace(receiverWalletID) == "" {
		httperror.BadRequest("receiver_wallet_id is required", nil, nil).Render(rw)
		return
	}

	var patchRequest PatchReceiverWalletStatusRequest
	err := json.NewDecoder(req.Body).Decode(&patchRequest)
	if err != nil {
		httperror.BadRequest("invalid request", err, nil).Render(rw)
		return
	}

	// validate request
	toStatus, err := data.ToReceiversWalletStatus(patchRequest.Status)
	if err != nil {
		errMsg := fmt.Sprintf("invalid status %q; valid values %v", patchRequest.Status, data.ReceiversWalletStatuses())
		httperror.BadRequest(errMsg, nil, nil).Render(rw)
		return
	}

	if scopeErr := h.ensureReceiverWalletActionAllowed(ctx, receiverWalletID, "receiver wallet not found"); scopeErr != nil {
		scopeErr.Render(rw)
		return
	}

	if err = h.validateAndUpdateStatus(ctx, receiverWalletID, toStatus); err != nil {
		if errors.Is(err, data.ErrRecordNotFound) {
			httperror.NotFound("receiver wallet not found", err, nil).Render(rw)
			return
		} else if errors.Is(err, ErrUnsupportedStatusTransition) {
			errMsg := fmt.Sprintf("switching to status %q is not supported", toStatus)
			httperror.BadRequest(errMsg, nil, nil).Render(rw)
			return
		} else if errors.Is(err, data.ErrWalletNotRegistered) {
			httperror.BadRequest("receiver wallet is not registered", err, nil).Render(rw)
			return
		} else if errors.Is(err, data.ErrUnregisterUserManagedWallet) {
			httperror.BadRequest("user managed wallet cannot be unregistered", err, nil).Render(rw)
			return
		} else if errors.Is(err, data.ErrPaymentsInProgressForWallet) {
			httperror.BadRequest("wallet has payments in progress", err, nil).Render(rw)
			return
		}
		httperror.InternalError(ctx, "", err, nil).Render(rw)
		return
	}

	okMessage := fmt.Sprintf("receiver wallet status updated to %q", toStatus)
	httpjson.RenderStatus(rw, http.StatusOK, map[string]string{"message": okMessage}, httpjson.JSON)
}

// validateAndUpdateStatus validates the status transition and updates the receiver wallet status.
func (h ReceiverWalletsHandler) validateAndUpdateStatus(ctx context.Context, receiverWalletID string, toStatus data.ReceiversWalletStatus) error {
	switch toStatus {
	case data.ReadyReceiversWalletStatus:
		err := h.Models.ReceiverWallet.UpdateStatusToReady(ctx, receiverWalletID)
		if err != nil {
			return fmt.Errorf("updating receiver wallet %s: %w", receiverWalletID, err)
		}
		return nil
	default:
		return ErrUnsupportedStatusTransition
	}
}

type PatchReceiverWalletRequest struct {
	StellarAddress string  `json:"stellar_address"`
	StellarMemo    *string `json:"stellar_memo,omitempty"`
}

// PatchReceiverWallet updates a receiver wallet's Stellar address and memo for user-managed wallets
func (h ReceiverWalletsHandler) PatchReceiverWallet(rw http.ResponseWriter, req *http.Request) {
	ctx := req.Context()

	receiverWalletID := chi.URLParam(req, "receiver_wallet_id")
	if strings.TrimSpace(receiverWalletID) == "" {
		httperror.BadRequest("receiver_wallet_id is required", nil, nil).Render(rw)
		return
	}

	receiverID := chi.URLParam(req, "receiver_id")
	if strings.TrimSpace(receiverID) == "" {
		httperror.BadRequest("receiver_id is required", nil, nil).Render(rw)
		return
	}

	// Parse the request body into our DTO structure
	var patchRequest PatchReceiverWalletRequest
	err := json.NewDecoder(req.Body).Decode(&patchRequest)
	if err != nil {
		httperror.BadRequest("invalid request body", err, nil).Render(rw)
		return
	}

	// Validate required fields in the request body
	patchRequest.StellarAddress = strings.TrimSpace(patchRequest.StellarAddress)
	if patchRequest.StellarAddress == "" {
		httperror.BadRequest("stellar_address is required", nil, nil).Render(rw)
		return
	}

	// Validate that stellar_address is a valid Stellar address
	if !utils.IsValidPaymentDestination(patchRequest.StellarAddress) {
		httperror.BadRequest("stellar_address must be a valid Stellar account, muxed account or contract address", nil, nil).Render(rw)
		return
	}

	if scopeErr := ensureReceiverActionAllowed(ctx, h.AuthManager, h.Models, h.Models.DBConnectionPool, receiverID,
		data.FinancialControllerUserRole, data.InitiatorUserRole); scopeErr != nil {
		scopeErr.Render(rw)
		return
	}

	updatedReceiverWallet, err := db.RunInTransactionWithResult(ctx, h.Models.DBConnectionPool, nil, func(dbTx db.DBTransaction) (*data.ReceiverWallet, error) {
		// 1: Validate existing receiver wallet
		currentReceiverWallet, txErr := h.Models.ReceiverWallet.GetByID(ctx, dbTx, receiverWalletID)
		if txErr != nil {
			if errors.Is(txErr, data.ErrRecordNotFound) {
				return nil, httperror.NotFound("receiver wallet not found", txErr, nil)
			}
			return nil, fmt.Errorf("getting receiver wallet by ID %s: %w", receiverWalletID, txErr)
		}

		// Belonging to another receiver answers the same as not existing: the caller is only entitled
		// to the receiver in the URL, so anything else must not be confirmed.
		if currentReceiverWallet.Receiver.ID != receiverID {
			return nil, httperror.NotFound("receiver wallet not found", nil, nil)
		}

		if !currentReceiverWallet.Wallet.UserManaged {
			return nil, httperror.BadRequest("Cannot edit stellar address for non-user-managed wallet", nil, nil)
		}

		// 2: Prepare the wallet update with new address and optional memo
		walletUpdate := data.ReceiverWalletUpdate{
			StellarAddress: patchRequest.StellarAddress,
		}

		// 3. Validate memo if provided
		if patchRequest.StellarMemo != nil {
			trimmed := strings.TrimSpace(*patchRequest.StellarMemo)
			*patchRequest.StellarMemo = trimmed
		}
		memoProvided := patchRequest.StellarMemo != nil
		isMuxedAccount := strkey.IsValidMuxedAccountEd25519PublicKey(patchRequest.StellarAddress)
		if isMuxedAccount || strkey.IsValidContractAddress(patchRequest.StellarAddress) {
			clearMemoMsg := "Clear memo before assigning a contract address"
			memoNotSupportedMsg := "Memos are not supported for contract addresses"
			if isMuxedAccount {
				clearMemoMsg = "Clear memo before assigning a muxed account"
				memoNotSupportedMsg = "Memos are not supported for muxed accounts"
			}

			// An empty memo must be explicitly provided to clear existing memos if replacing with an address that doesn't
			// support them
			if (currentReceiverWallet.StellarMemo != "" || currentReceiverWallet.StellarMemoType != "") && !memoProvided {
				return nil, httperror.BadRequest(clearMemoMsg, nil, nil)
			}

			// Reject any non-empty memo
			if memoProvided && *patchRequest.StellarMemo != "" {
				return nil, httperror.BadRequest(memoNotSupportedMsg, nil, nil)
			}

			if memoProvided {
				walletUpdate.StellarMemo = utils.StringPtr("")
				walletUpdate.StellarMemoType = utils.Ptr(schema.MemoType(""))
			}
		} else if memoProvided {
			// Validate the memo for classic accounts
			memoType, memoErr := validators.ValidateWalletAddressMemo(patchRequest.StellarAddress, *patchRequest.StellarMemo)
			if memoErr != nil {
				return nil, fmt.Errorf("validating memo %s: %w", *patchRequest.StellarMemo, memoErr)
			}

			walletUpdate.StellarMemo = patchRequest.StellarMemo
			walletUpdate.StellarMemoType = &memoType
		}

		// 4: Update the receiver wallet
		if txErr = h.Models.ReceiverWallet.Update(ctx, receiverWalletID, walletUpdate, dbTx); txErr != nil {
			return nil, fmt.Errorf("updating receiver wallet %s: %w", receiverWalletID, txErr)
		}

		// 5: Retrieve the updated receiver wallet
		updatedWallet, txErr := h.Models.ReceiverWallet.GetByID(ctx, dbTx, receiverWalletID)
		if txErr != nil {
			return nil, fmt.Errorf("getting updated receiver wallet %s: %w", receiverWalletID, txErr)
		}

		return updatedWallet, nil
	})
	if err != nil {
		var httpErr *httperror.HTTPError
		if errors.As(err, &httpErr) {
			httpErr.Render(rw)
			return
		}

		// Handle duplicate stellar address
		if errors.Is(err, data.ErrDuplicateWalletAddress) {
			httperror.Conflict("The provided wallet address is already associated with another user.", err, map[string]interface{}{
				"wallet_address": "wallet address must be unique",
			}).Render(rw)
			return
		}

		httperror.InternalError(ctx, "Error updating receiver wallet", err, nil).Render(rw)
		return
	}

	httpjson.RenderStatus(rw, http.StatusOK, updatedReceiverWallet, httpjson.JSON)
}
