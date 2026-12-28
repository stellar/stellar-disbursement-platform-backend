package paymentdispatchers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/stellar/go-stellar-sdk/support/log"

	"github.com/stellar/stellar-disbursement-platform-backend/db"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/circle"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/data"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/engine/signing"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/utils"
	"github.com/stellar/stellar-disbursement-platform-backend/pkg/schema"
)

var ErrCircleRecipientCreationFailedTooManyTimes = errors.New("circle recipient creation failed too many times")

const (
	// maxCircleRecipientCreationAttempts is the maximum number of attempts to create a Circle recipient before giving up.
	maxCircleRecipientCreationAttempts = 5
	// initialBackoffDelay is the initial delay for the retry policy when creating a Circle recipient. The retry policy
	// uses exponential backoff with this value as the starting point.
	initialBackoffDelay = 100 * time.Millisecond
	// circleRecipientApprovalTimeout is how long after its creation a Circle recipient may stay pending or inactive
	// (Circle's 24h new-recipient hold included) before a new one is registered.
	circleRecipientApprovalTimeout = 48 * time.Hour
)

type CirclePaymentPayoutDispatcher struct {
	sdpModels           *data.Models
	circleService       circle.ServiceInterface
	distAccountResolver signing.DistributionAccountResolver
	memoResolver        MemoResolverInterface
}

func NewCirclePaymentPayoutDispatcher(sdpModels *data.Models, circleService circle.ServiceInterface, distAccountResolver signing.DistributionAccountResolver) *CirclePaymentPayoutDispatcher {
	return &CirclePaymentPayoutDispatcher{
		sdpModels:           sdpModels,
		circleService:       circleService,
		distAccountResolver: distAccountResolver,
		memoResolver:        &MemoResolver{Organizations: sdpModels.Organizations},
	}
}

func (c *CirclePaymentPayoutDispatcher) DispatchPayments(ctx context.Context, sdpDBTx db.DBTransaction, tenantID string, paymentsToDispatch []*data.Payment) error {
	if len(paymentsToDispatch) == 0 {
		return nil
	}

	distAccount, err := c.distAccountResolver.DistributionAccountFromContext(ctx)
	if err != nil {
		return fmt.Errorf("getting distribution account: %w", err)
	}

	if !distAccount.Type.IsCircle() {
		return fmt.Errorf("distribution account is not a Circle account for tenant %s", tenantID)
	}

	circleWalletID := distAccount.CircleWalletID
	return c.sendPaymentsToCircle(ctx, sdpDBTx, circleWalletID, paymentsToDispatch)
}

func (c *CirclePaymentPayoutDispatcher) SupportedPlatform() schema.Platform {
	return schema.CirclePlatform
}

var _ PaymentDispatcherInterface = (*CirclePaymentPayoutDispatcher)(nil)

func (c *CirclePaymentPayoutDispatcher) sendPaymentsToCircle(ctx context.Context, sdpDBTx db.DBTransaction, circleWalletID string, paymentsToSubmit []*data.Payment) error {
	for _, payment := range paymentsToSubmit {
		// 1. Ensure the recipient is ready
		recipient, err := c.ensureRecipientIsReadyWithRetry(ctx, *payment.ReceiverWallet, initialBackoffDelay)
		if err != nil {
			// 2. If the recipient creation fails, set the payment status to failed
			err = fmt.Errorf("failed to create Circle recipient for payment ID %s: %w", payment.ID, err)
			log.Ctx(ctx).Error(err)
			err = c.sdpModels.Payment.UpdateStatus(ctx, sdpDBTx, payment.ID, data.FailedPaymentStatus, utils.Ptr(err.Error()), "")
			if err != nil {
				return fmt.Errorf("marking payment as failed: %w", err)
			}
			continue
		}

		// 3. Create a new circle transfer request
		transferRequest, err := c.sdpModels.CircleTransferRequests.GetOrInsert(ctx, payment.ID)
		if err != nil {
			return fmt.Errorf("inserting circle transfer request: %w", err)
		}

		// 4. Submit the payment to Circle
		payout, err := c.circleService.SendPayout(ctx, circle.PaymentRequest{
			APIType:          circle.APITypePayouts,
			SourceWalletID:   circleWalletID,
			RecipientID:      recipient.CircleRecipientID,
			Amount:           payment.Amount,
			StellarAssetCode: payment.Asset.Code,
			IdempotencyKey:   transferRequest.IdempotencyKey,
		})
		if err != nil {
			var cAPIErr *circle.APIError
			// 5.1. If the destination address is invalid, mark the recipient as failed
			if errors.As(err, &cAPIErr) && slices.Contains(circle.DestinationAddressErrorCodes, cAPIErr.Code) {
				log.Ctx(ctx).Error("the destination address is deemed invalid by Circle, marking the recipient as denied...")
				_, cRecipientUpdateErr := c.sdpModels.CircleRecipient.Update(ctx, recipient.ReceiverWalletID, data.CircleRecipientUpdate{Status: data.CircleRecipientStatusDenied})
				if cRecipientUpdateErr != nil {
					return fmt.Errorf("updating Circle recipient status: %w", cRecipientUpdateErr)
				}
			}

			// 5.2 If the payout fails, set the payment status to failed
			err = fmt.Errorf("failed to submit payment ID %s to Circle: %w", payment.ID, err)
			log.Ctx(ctx).Error(err)
			err = c.sdpModels.Payment.UpdateStatus(ctx, sdpDBTx, payment.ID, data.FailedPaymentStatus, utils.Ptr(err.Error()), "")
			if err != nil {
				return fmt.Errorf("marking payment as failed: %w", err)
			}

			continue
		}

		// 6. Update the circle transfer request with the response from Circle
		if err = c.updateCircleTransferRequest(ctx, sdpDBTx, circleWalletID, payout, transferRequest); err != nil {
			return fmt.Errorf("updating circle transfer request: %w", err)
		}

		// 7. Update the payment status based on the transfer status
		if err = c.updatePaymentStatusForCirclePayout(ctx, sdpDBTx, payout, payment, recipient.CircleRecipientID); err != nil {
			return fmt.Errorf("updating payment status for Circle transfer: %w", err)
		}
	}

	return nil
}

// updateCircleTransferRequest updates the circle_transfer_request table with the response from Circle POST /payouts.
func (c *CirclePaymentPayoutDispatcher) updateCircleTransferRequest(
	ctx context.Context,
	sdpDBTx db.DBTransaction,
	circleWalletID string,
	payout *circle.Payout,
	transferRequest *data.CircleTransferRequest,
) error {
	if payout == nil {
		return fmt.Errorf("payout cannot be nil")
	}

	jsonBody, err := json.Marshal(payout)
	if err != nil {
		return fmt.Errorf("converting transfer body to json: %w", err)
	}

	var completedAt *time.Time
	circleStatus := data.CircleTransferStatus(payout.Status)
	if circleStatus.IsCompleted() {
		completedAt = utils.TimePtr(time.Now())
	}

	_, err = c.sdpModels.CircleTransferRequests.Update(ctx, sdpDBTx, transferRequest.IdempotencyKey, data.CircleTransferRequestUpdate{
		CirclePayoutID: payout.ID,
		Status:         circleStatus,
		ResponseBody:   jsonBody,
		SourceWalletID: circleWalletID,
		CompletedAt:    completedAt,
	})
	if err != nil {
		return fmt.Errorf("updating circle transfer request: %w", err)
	}

	return nil
}

// updatePaymentStatusForCirclePayout sets the payment status from Circle's payout. A payout for another recipient than
// requestedRecipientID was made earlier under the same idempotency key: it is recorded with a note and never resent.
func (c *CirclePaymentPayoutDispatcher) updatePaymentStatusForCirclePayout(ctx context.Context, sdpDBTx db.DBTransaction, payout *circle.Payout, payment *data.Payment, requestedRecipientID string) error {
	paymentStatus, err := payout.Status.ToPaymentStatus()
	if err != nil {
		return fmt.Errorf("converting CIRCLE payout status to SDP Payment status: %w", err)
	}

	statusMsg := fmt.Sprintf("Payout ID %s has status=%s in Circle", payout.ID, payout.Status)
	if payout.Destination.ID != "" && payout.Destination.ID != requestedRecipientID {
		log.Ctx(ctx).Errorf("Circle returned payout %q for recipient %q instead of %q for payment ID %s", payout.ID, payout.Destination.ID, requestedRecipientID, payment.ID)
		statusMsg += fmt.Sprintf(". Circle returned it for recipient %s, not the current recipient %s: it was submitted earlier under the same idempotency key and is not sent again", payout.Destination.ID, requestedRecipientID)
	}
	err = c.sdpModels.Payment.UpdateStatus(ctx, sdpDBTx, payment.ID, paymentStatus, &statusMsg, payout.TransactionHash)
	if err != nil {
		return fmt.Errorf("marking payment as %s: %w", paymentStatus, err)
	}

	return nil
}

// getOrCreateRecipient gets or creates a circle_recipient entry from the database for the given receiver_wallet_id.
func (c *CirclePaymentPayoutDispatcher) getOrCreateRecipient(ctx context.Context, receiverWallet data.ReceiverWallet) (*data.CircleRecipient, error) {
	dataRecipient, err := c.sdpModels.CircleRecipient.GetByReceiverWalletID(ctx, receiverWallet.ID)

	if errors.Is(err, data.ErrRecordNotFound) {
		// DOES NOT EXIST in the DB
		log.Ctx(ctx).Infof("Inserting circle_recipient for receiver_wallet_id %q...", receiverWallet.ID)
		dataRecipient, err = c.sdpModels.CircleRecipient.Insert(ctx, receiverWallet.ID)
		if err != nil {
			return nil, fmt.Errorf("inserting Circle recipient: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("getting Circle recipient: %w", err)
	}

	return dataRecipient, nil
}

// submitRecipientToCircle posts the recipient's idempotency key and destination to Circle and records Circle's reply.
func (c *CirclePaymentPayoutDispatcher) submitRecipientToCircle(ctx context.Context, receiverWallet data.ReceiverWallet, dataRecipient *data.CircleRecipient, memo schema.Memo) (*data.CircleRecipient, error) {
	nickname := receiverWallet.ID
	if receiverWallet.Receiver.PhoneNumber != "" {
		nickname = receiverWallet.Receiver.PhoneNumber
	}

	recipient, err := c.circleService.PostRecipient(ctx, circle.RecipientRequest{
		IdempotencyKey: dataRecipient.IdempotencyKey,
		Address:        receiverWallet.StellarAddress,
		AddressTag:     memo.Value,
		Chain:          circle.StellarChainCode,
		Metadata: circle.RecipientMetadata{
			Nickname: nickname,
			Email:    receiverWallet.Receiver.Email,
		},
	})
	if err != nil {
		errorBody, marshalErr := json.Marshal(map[string]string{"error": err.Error()})
		if marshalErr != nil {
			return nil, fmt.Errorf("marshalling Circle recipient error: %w", marshalErr)
		}
		if updateErr := c.recordFailedRecipientAttempt(ctx, dataRecipient, errorBody); updateErr != nil {
			return nil, updateErr
		}
		return nil, fmt.Errorf("creating Circle recipient: %w", err)
	}

	recipientJSON, err := json.Marshal(recipient)
	if err != nil {
		return nil, fmt.Errorf("marshalling Circle recipient: %w", err)
	}

	// Never store or pay a recipient bound to another destination: retry under a new key.
	if recipient.Address != receiverWallet.StellarAddress || recipient.AddressTag != memo.Value {
		log.Ctx(ctx).Errorf("Circle returned recipient %q for another destination than receiver_wallet_id %q, registering a new one", recipient.ID, dataRecipient.ReceiverWalletID)
		if err = c.replaceRecipientKey(ctx, dataRecipient, receiverWallet.StellarAddress, memo.Value, recipientJSON); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("circle recipient %s does not match the requested destination", recipient.ID)
	}

	dataRecipientStatus, err := data.ParseRecipientStatus(recipient.Status)
	if err != nil {
		if updateErr := c.recordFailedRecipientAttempt(ctx, dataRecipient, recipientJSON); updateErr != nil {
			return nil, updateErr
		}
		return nil, fmt.Errorf("parsing Circle recipient status: %w", err)
	}

	if recipientApprovalTimedOut(recipient, dataRecipientStatus) {
		log.Ctx(ctx).Warnf("Circle recipient %q not approved %s after its creation (status %s), registering a new one for receiver_wallet_id %q", recipient.ID, circleRecipientApprovalTimeout, dataRecipientStatus, dataRecipient.ReceiverWalletID)
		if err = c.replaceRecipientKey(ctx, dataRecipient, receiverWallet.StellarAddress, memo.Value, recipientJSON); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("circle recipient %s not approved after %s", recipient.ID, circleRecipientApprovalTimeout)
	}

	dataRecipient, err = c.sdpModels.CircleRecipient.Update(ctx, dataRecipient.ReceiverWalletID, data.CircleRecipientUpdate{
		CircleRecipientID: recipient.ID,
		Status:            dataRecipientStatus,
		ResponseBody:      recipientJSON,
		SyncAttempts:      dataRecipient.SyncAttempts + 1,
		LastSyncAttemptAt: time.Now(),
	})
	if err != nil {
		return nil, fmt.Errorf("updating Circle recipient: %w", err)
	}

	return dataRecipient, nil
}

// recordFailedRecipientAttempt counts a submission that produced no usable recipient and stores Circle's reply.
func (c *CirclePaymentPayoutDispatcher) recordFailedRecipientAttempt(ctx context.Context, dataRecipient *data.CircleRecipient, responseBody []byte) error {
	_, err := c.sdpModels.CircleRecipient.Update(ctx, dataRecipient.ReceiverWalletID, data.CircleRecipientUpdate{
		SyncAttempts:      dataRecipient.SyncAttempts + 1,
		LastSyncAttemptAt: time.Now(),
		ResponseBody:      responseBody,
	})
	if err != nil {
		return fmt.Errorf("updating Circle recipient after a failed attempt: %w", err)
	}
	return nil
}

// replaceRecipientKey records the failed attempt and gives the recipient a new key for the same destination, so the
// next attempt registers a new Circle recipient.
func (c *CirclePaymentPayoutDispatcher) replaceRecipientKey(ctx context.Context, dataRecipient *data.CircleRecipient, stellarAddress, stellarMemo string, responseBody []byte) error {
	if err := c.recordFailedRecipientAttempt(ctx, dataRecipient, responseBody); err != nil {
		return err
	}
	if _, err := c.sdpModels.CircleRecipient.RebindIdempotencyKey(ctx, dataRecipient.ReceiverWalletID, stellarAddress, stellarMemo, false); err != nil {
		return fmt.Errorf("replacing Circle recipient idempotency key: %w", err)
	}
	return nil
}

// recipientApprovalTimedOut reports whether Circle still has the recipient pending or inactive
// circleRecipientApprovalTimeout after creating it. A missing or unreadable createDate never counts.
func recipientApprovalTimedOut(recipient *circle.Recipient, status data.CircleRecipientStatus) bool {
	if status != data.CircleRecipientStatusPending && status != data.CircleRecipientStatusInactive {
		return false
	}
	createdAt, err := time.Parse(time.RFC3339, recipient.CreateDate)
	return err == nil && time.Since(createdAt) > circleRecipientApprovalTimeout
}

// ensureRecipientIsReady ensures that the recipient is ready to receive payments, creating it in the database and in
// the Circle API if needed.
func (c *CirclePaymentPayoutDispatcher) ensureRecipientIsReady(ctx context.Context, receiverWallet data.ReceiverWallet) (*data.CircleRecipient, error) {
	memo, err := c.memoResolver.GetMemo(ctx, receiverWallet)
	if err != nil {
		return nil, fmt.Errorf("getting memo: %w", err)
	}

	dataRecipient, err := c.getOrCreateRecipient(ctx, receiverWallet)
	if err != nil {
		return nil, fmt.Errorf("getting or creating Circle recipient: %w", err)
	}

	// The key is only ever sent with the destination it is bound to.
	switch {
	case dataRecipient.StellarAddress == "":
		// New row, or a row whose destination was never recorded.
		dataRecipient, err = c.sdpModels.CircleRecipient.RebindIdempotencyKey(ctx, dataRecipient.ReceiverWalletID, receiverWallet.StellarAddress, memo.Value, false)
	case dataRecipient.StellarAddress != receiverWallet.StellarAddress || dataRecipient.StellarMemo != memo.Value:
		log.Ctx(ctx).Warnf("Memo or Address changed for circle_recipient with receiver_wallet_id %q, registering a new recipient...", dataRecipient.ReceiverWalletID)
		dataRecipient, err = c.sdpModels.CircleRecipient.RebindIdempotencyKey(ctx, dataRecipient.ReceiverWalletID, receiverWallet.StellarAddress, memo.Value, true)
	case dataRecipient.Status == data.CircleRecipientStatusActive:
		return dataRecipient, nil
	case dataRecipient.Status == data.CircleRecipientStatusDenied || dataRecipient.Status == data.CircleRecipientStatusFailed:
		dataRecipient, err = c.sdpModels.CircleRecipient.RebindIdempotencyKey(ctx, dataRecipient.ReceiverWalletID, receiverWallet.StellarAddress, memo.Value, false)
	}
	if err != nil {
		return nil, fmt.Errorf("rebinding Circle recipient idempotency key: %w", err)
	}

	// NULL, pending and inactive (Circle's new-recipient hold) resend the same key: Circle replies with the current status.
	if dataRecipient.SyncAttempts >= maxCircleRecipientCreationAttempts {
		return nil, ErrCircleRecipientCreationFailedTooManyTimes
	}

	dataRecipient, err = c.submitRecipientToCircle(ctx, receiverWallet, dataRecipient, memo)
	if err != nil {
		return nil, fmt.Errorf("submitting recipient to Circle: %w", err)
	}

	return dataRecipient, nil
}

// calls ensureRecipientIsReadyWithRetry with a retry policy.
func (c *CirclePaymentPayoutDispatcher) ensureRecipientIsReadyWithRetry(ctx context.Context, receiverWallet data.ReceiverWallet, initialDelay time.Duration) (*data.CircleRecipient, error) {
	if initialDelay <= 0 || initialDelay > time.Second {
		initialDelay = initialBackoffDelay
	}

	var recipient *data.CircleRecipient
	err := retry.Do(
		func() error {
			var err error
			recipient, err = c.ensureRecipientIsReady(ctx, receiverWallet)
			if err != nil {
				if errors.Is(err, ErrCircleRecipientCreationFailedTooManyTimes) {
					return retry.Unrecoverable(err) // Stop retrying on this specific error
				}
				return err
			}

			// Check the recipient status
			if recipient.Status != data.CircleRecipientStatusActive {
				// Retry if the status isn't "completed"
				return fmt.Errorf("recipient not ready, status: %s", recipient.Status)
			}

			// Successful case, no retry needed
			return nil
		},
		retry.Attempts(maxCircleRecipientCreationAttempts), // Maximum attempts
		retry.DelayType(retry.BackOffDelay),                // Exponential backoff
		retry.Delay(initialDelay),                          // Initial delay (optional, default is 100ms)
		retry.Context(ctx),                                 // Respect the context's cancellation
	)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure recipient is ready: %w", err)
	}

	return recipient, nil
}
