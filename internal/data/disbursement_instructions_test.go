package data

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/stellar-disbursement-platform-backend/db"
	"github.com/stellar/stellar-disbursement-platform-backend/db/dbtest"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/testutils"
	"github.com/stellar/stellar-disbursement-platform-backend/pkg/schema"
)

func Test_DisbursementInstructionModel_ProcessAll(t *testing.T) {
	dbt := dbtest.Open(t)
	defer dbt.Close()

	ctx := context.Background()
	dbConnectionPool, outerErr := db.OpenDBConnectionPool(dbt.DSN)
	require.NoError(t, outerErr)
	defer dbConnectionPool.Close()

	asset := CreateAssetFixture(t, ctx, dbConnectionPool, "USDC", "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVV")
	wallet := CreateWalletFixture(t, ctx, dbConnectionPool, "wallet1", "https://www.wallet.com", "www.wallet.com", "wallet1://")

	disbursement := CreateDraftDisbursementFixture(t, ctx, dbConnectionPool, &DisbursementModel{dbConnectionPool: dbConnectionPool}, Disbursement{
		Name:   "disbursement1",
		Asset:  asset,
		Wallet: wallet,
	})

	emailDisbursement := CreateDraftDisbursementFixture(t, ctx, dbConnectionPool, &DisbursementModel{dbConnectionPool: dbConnectionPool}, Disbursement{
		Name:                    "disbursement2",
		Asset:                   asset,
		Wallet:                  wallet,
		RegistrationContactType: RegistrationContactTypeEmail,
	})

	di := NewDisbursementInstructionModel(dbConnectionPool)

	smsInstruction1 := DisbursementInstruction{
		Phone:             "+380-12-345-671",
		Amount:            "100.01",
		ID:                "123456781",
		VerificationValue: "1990-01-01",
	}

	smsInstruction2 := DisbursementInstruction{
		Phone:             "+380-12-345-672",
		Amount:            "100.02",
		ID:                "123456782",
		VerificationValue: "1990-01-02",
	}

	smsInstruction3 := DisbursementInstruction{
		Phone:             "+380-12-345-673",
		Amount:            "100.03",
		ID:                "123456783",
		VerificationValue: "1990-01-03",
		ExternalPaymentID: "abc123",
	}

	emailInstruction1 := DisbursementInstruction{
		Email:             "receiver1@stellar.org",
		Amount:            "100.01",
		ID:                "123456781",
		VerificationValue: "1990-01-01",
	}

	emailInstruction2 := DisbursementInstruction{
		Email:             "receiver2@stellar.org",
		Amount:            "100.02",
		ID:                "123456782",
		VerificationValue: "1990-01-02",
	}

	emailInstruction3 := DisbursementInstruction{
		Email:             "receiver3@stellar.org",
		Amount:            "100.03",
		ID:                "123456783",
		VerificationValue: "1990-01-03",
	}

	smsInstructions := []*DisbursementInstruction{&smsInstruction1, &smsInstruction2, &smsInstruction3}
	emailInstructions := []*DisbursementInstruction{&emailInstruction1, &emailInstruction2, &emailInstruction3}
	expectedPhoneNumbers := []string{smsInstruction1.Phone, smsInstruction2.Phone, smsInstruction3.Phone}
	expectedEmails := []string{emailInstruction1.Email, emailInstruction2.Email, emailInstruction3.Email}
	expectedExternalIDs := []string{smsInstruction1.ID, smsInstruction2.ID, smsInstruction3.ID}
	expectedPayments := []string{smsInstruction1.Amount, smsInstruction2.Amount, smsInstruction3.Amount}
	expectedExternalPaymentIDs := []string{smsInstruction3.ExternalPaymentID}

	disbursementUpdate := &DisbursementUpdate{
		ID:          disbursement.ID,
		FileName:    "instructions.csv",
		FileContent: CreateInstructionsFixture(t, smsInstructions),
	}

	knownWalletDisbursement := CreateDraftDisbursementFixture(t, ctx, dbConnectionPool, &DisbursementModel{dbConnectionPool: dbConnectionPool}, Disbursement{
		Name:                    "disbursement with provided receiver wallets",
		Asset:                   asset,
		Wallet:                  wallet,
		RegistrationContactType: RegistrationContactTypePhoneAndWalletAddress,
	})

	knownWalletDisbursementUpdate := func(instructions []*DisbursementInstruction) *DisbursementUpdate {
		return &DisbursementUpdate{
			ID:          knownWalletDisbursement.ID,
			FileName:    "instructions.csv",
			FileContent: CreateInstructionsFixture(t, instructions),
		}
	}

	cleanup := func() {
		DeleteAllPaymentsFixtures(t, ctx, dbConnectionPool)
		DeleteAllReceiverVerificationFixtures(t, ctx, dbConnectionPool)
		DeleteAllReceiverWalletsFixtures(t, ctx, dbConnectionPool)
		DeleteAllReceiversFixtures(t, ctx, dbConnectionPool)
	}

	t.Run("failure - invalid wallet address for known wallet address instructions", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		instructions := []*DisbursementInstruction{
			{
				WalletAddress: "GCVL44LFV3BFI627ABY3YRITFBRJVXUQVPLXQ3LISMI5UVKS5LHWTPT6",
				Amount:        "100.01",
				ID:            "1",
				Phone:         "+380-12-345-679",
			},
		}

		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       instructions,
			Disbursement:       knownWalletDisbursement,
			DisbursementUpdate: knownWalletDisbursementUpdate(instructions),
		})
		assert.ErrorContains(t, err, "validating receiver wallet update: invalid stellar address")
	})

	t.Run("failure - receiver wallet address mismatch for known wallet address instructions", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		firstInstruction := []*DisbursementInstruction{
			{
				WalletAddress: "GCVL44LFV3BFI627ABY3YRITFBRJVXUQVPLXQ3LISMI5UVKS5LHWTPT7",
				Amount:        "100.01",
				ID:            "1",
				Phone:         "+380-12-345-671",
			},
		}
		update := knownWalletDisbursementUpdate(firstInstruction)
		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       firstInstruction,
			Disbursement:       knownWalletDisbursement,
			DisbursementUpdate: update,
		})
		require.NoError(t, err)

		mismatchAddressInstruction := []*DisbursementInstruction{
			{
				WalletAddress: "GC524YE6Z6ISMNLHWFYXQZRR5DTF2A75DYE5TE6G7UMZJ6KZRNVHPOQS",
				Amount:        "100.02",
				ID:            "1",
				Phone:         "+380-12-345-671",
			},
		}
		mismatchUpdate := knownWalletDisbursementUpdate(mismatchAddressInstruction)
		err = di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       mismatchAddressInstruction,
			Disbursement:       knownWalletDisbursement,
			DisbursementUpdate: mismatchUpdate,
		})
		assert.ErrorIs(t, err, ErrReceiverWalletAddressMismatch)
		assert.EqualError(t, err, "registering supplied wallets: receiver wallet address mismatch: line 2 - wallet address for +380-12-345-671 differs from the registered wallet")
	})

	t.Run("success - known muxed accounts sharing the same base account", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		instructions := []*DisbursementInstruction{
			{
				WalletAddress: "MB3SAK22KSTIFQAV5GCDNPW7RTQCWGFDKALBY5KJ3JRF2DLSED3E6AAAAAAAAAAAAHVVG",
				Amount:        "100.01",
				ID:            "1",
				Phone:         "+380-12-345-671",
			},
			{
				WalletAddress: "MB3SAK22KSTIFQAV5GCDNPW7RTQCWGFDKALBY5KJ3JRF2DLSED3E6AAAAAAAAAAAAKEGG",
				Amount:        "100.02",
				ID:            "2",
				Phone:         "+380-12-345-672",
			},
		}
		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       instructions,
			Disbursement:       knownWalletDisbursement,
			DisbursementUpdate: knownWalletDisbursementUpdate(instructions),
		})
		require.NoError(t, err)

		wantAddresses := []string{instructions[0].WalletAddress, instructions[1].WalletAddress}

		var gotAddresses []string
		err = dbTx.SelectContext(ctx, &gotAddresses, "SELECT stellar_address FROM receiver_wallets WHERE status = $1", RegisteredReceiversWalletStatus)
		require.NoError(t, err)
		assert.ElementsMatch(t, wantAddresses, gotAddresses)

		// The audit trigger copies the previous row on every update, so its table must fit muxed accounts too.
		_, err = dbTx.ExecContext(ctx, "UPDATE receiver_wallets SET status = $1 WHERE stellar_address = ANY($2)", FlaggedReceiversWalletStatus, pq.Array(wantAddresses))
		require.NoError(t, err)

		var gotAuditAddresses []string
		err = dbTx.SelectContext(ctx, &gotAuditAddresses, "SELECT DISTINCT stellar_address FROM receiver_wallets_audit WHERE stellar_address = ANY($1)", pq.Array(wantAddresses))
		require.NoError(t, err)
		assert.ElementsMatch(t, wantAddresses, gotAuditAddresses)
	})

	textMemoType := schema.MemoTypeText
	memoReuploadTestCases := []struct {
		name         string
		firstMemo    string
		seedMemoType *schema.MemoType
		reuploadMemo string
		wantErr      error
	}{
		{name: "failure - known wallet memo changed", firstMemo: "123456789", reuploadMemo: "987654321", wantErr: ErrReceiverWalletMemoMismatch},
		{name: "failure - known wallet memo dropped", firstMemo: "123456789", reuploadMemo: "", wantErr: ErrReceiverWalletMemoMismatch},
		{name: "failure - known wallet memo added", firstMemo: "", reuploadMemo: "123456789", wantErr: ErrReceiverWalletMemoMismatch},
		{name: "failure - known wallet memo type differs", firstMemo: "123456789", seedMemoType: &textMemoType, reuploadMemo: "123456789", wantErr: ErrReceiverWalletMemoMismatch},
		{name: "success - known wallet memo unchanged", firstMemo: "123456789", reuploadMemo: "123456789"},
		{name: "success - known wallet without memo", firstMemo: "", reuploadMemo: ""},
		{name: "success - known wallet without memo but with a leftover memo type", firstMemo: "", seedMemoType: &textMemoType, reuploadMemo: ""},
	}

	for _, tc := range memoReuploadTestCases {
		t.Run(tc.name, func(t *testing.T) {
			defer cleanup()
			dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

			upload := func(memo string) error {
				instructions := []*DisbursementInstruction{
					{
						WalletAddress:     "GCVL44LFV3BFI627ABY3YRITFBRJVXUQVPLXQ3LISMI5UVKS5LHWTPT7",
						WalletAddressMemo: memo,
						Amount:            "100.01",
						ID:                "1",
						Phone:             "+380-12-345-671",
					},
				}
				return di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
					UserID:             "user-id",
					Instructions:       instructions,
					Disbursement:       knownWalletDisbursement,
					DisbursementUpdate: knownWalletDisbursementUpdate(instructions),
				})
			}
			require.NoError(t, upload(tc.firstMemo))

			receivers, err := di.receiverModel.GetByContacts(ctx, dbTx, "+380-12-345-671")
			require.NoError(t, err)
			receiverWallets, err := di.receiverWalletModel.GetByReceiverIDsAndWalletID(ctx, dbTx, []string{receivers[0].ID}, wallet.ID)
			require.NoError(t, err)
			receiverWalletID := receiverWallets[0].ID
			if tc.seedMemoType != nil {
				err = di.receiverWalletModel.Update(ctx, receiverWalletID, ReceiverWalletUpdate{StellarMemoType: tc.seedMemoType}, dbTx)
				require.NoError(t, err)
			}
			before, err := di.receiverWalletModel.GetByID(ctx, dbTx, receiverWalletID)
			require.NoError(t, err)

			err = upload(tc.reuploadMemo)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				assert.EqualError(t, err, "registering supplied wallets: receiver wallet memo mismatch: line 2 - wallet memo for +380-12-345-671 differs from the registered wallet")
				return
			}
			require.NoError(t, err)

			after, err := di.receiverWalletModel.GetByID(ctx, dbTx, receiverWalletID)
			require.NoError(t, err)
			assert.Equal(t, RegisteredReceiversWalletStatus, after.Status)
			assert.Equal(t, before.StellarMemo, after.StellarMemo)
			assert.Equal(t, before.StellarMemoType, after.StellarMemoType)
		})
	}

	memos := []schema.Memo{
		{},
		{Value: "123456789", Type: schema.MemoTypeID},
		{Value: "this is a valid memo text", Type: schema.MemoTypeText},
		{Value: "12f37f82eb6708daa0ac372a1a67a0f33efa6a9cd213ed430517e45fefb51577", Type: schema.MemoTypeHash},
	}

	for _, memo := range memos {
		t.Run(fmt.Sprintf("success - known [WalletAddress,%s]", memo.Type), func(t *testing.T) {
			defer cleanup()
			dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

			instructions := []*DisbursementInstruction{
				{
					WalletAddress:     "GCVL44LFV3BFI627ABY3YRITFBRJVXUQVPLXQ3LISMI5UVKS5LHWTPT7",
					WalletAddressMemo: memo.Value,
					Amount:            "100.01",
					ID:                "1",
					Phone:             "+380-12-345-671",
				},
				{
					WalletAddress:     "GC524YE6Z6ISMNLHWFYXQZRR5DTF2A75DYE5TE6G7UMZJ6KZRNVHPOQS",
					WalletAddressMemo: memo.Value,
					Amount:            "100.02",
					ID:                "2",
					Phone:             "+380-12-345-672",
				},
			}

			update := knownWalletDisbursementUpdate(instructions)
			err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
				UserID:             "user-id",
				Instructions:       instructions,
				Disbursement:       knownWalletDisbursement,
				DisbursementUpdate: update,
			})
			require.NoError(t, err)

			// Verify Receivers
			receivers, err := di.receiverModel.GetByContacts(ctx, dbTx, instructions[0].Phone, instructions[1].Phone)
			require.NoError(t, err)
			assertEqualReceivers(t, []string{instructions[0].Phone, instructions[1].Phone}, []string{"1", "2"}, receivers)

			// Verify Receiver Verifications
			receiver1Verifications, err := di.receiverVerificationModel.GetAllByReceiverID(ctx, dbConnectionPool, receivers[0].ID)
			require.NoError(t, err)
			assert.Len(t, receiver1Verifications, 0)
			receiver2Verifications, err := di.receiverVerificationModel.GetAllByReceiverID(ctx, dbConnectionPool, receivers[1].ID)
			require.NoError(t, err)
			assert.Len(t, receiver2Verifications, 0)

			// Verify Receiver Wallets
			receiverWallets, err := di.receiverWalletModel.GetWithReceiverIDs(ctx, dbTx, []string{receivers[0].ID, receivers[1].ID})
			require.NoError(t, err)
			assert.Len(t, receiverWallets, 2)
			for _, receiverWallet := range receiverWallets {
				assert.Equal(t, wallet.ID, receiverWallet.Wallet.ID)
				assert.Contains(t, []string{instructions[0].WalletAddress, instructions[1].WalletAddress}, receiverWallet.StellarAddress)
				assert.Contains(t, []string{instructions[0].WalletAddressMemo, instructions[1].WalletAddressMemo}, receiverWallet.StellarMemo)
				assert.Equal(t, RegisteredReceiversWalletStatus, receiverWallet.Status)
			}

			// Verify Payments
			actualPayments := GetPaymentsByDisbursementID(t, ctx, dbTx, knownWalletDisbursement.ID)
			assert.Len(t, actualPayments, 2)
			assert.Contains(t, actualPayments, instructions[0].Amount)
			assert.Contains(t, actualPayments, instructions[1].Amount)

			actualExternalPaymentIDs := GetExternalPaymentIDsByDisbursementID(t, ctx, dbTx, knownWalletDisbursement.ID)
			assert.Len(t, actualExternalPaymentIDs, 0)

			// Verify Disbursement
			actualDisbursement, err := di.disbursementModel.Get(ctx, dbTx, knownWalletDisbursement.ID)
			require.NoError(t, err)
			assert.Equal(t, ReadyDisbursementStatus, actualDisbursement.Status)
			assert.Equal(t, update.FileContent, actualDisbursement.FileContent)
			assert.Equal(t, update.FileName, actualDisbursement.FileName)
		})
	}

	t.Run("success - sms instructions", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       smsInstructions,
			Disbursement:       disbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.NoError(t, err)

		// Verify Receivers
		receivers, err := di.receiverModel.GetByContacts(ctx, dbTx, smsInstruction1.Phone, smsInstruction2.Phone, smsInstruction3.Phone)
		require.NoError(t, err)
		assertEqualReceivers(t, expectedPhoneNumbers, expectedExternalIDs, receivers)

		// Verify ReceiverVerifications
		receiverVerifications, err := di.receiverVerificationModel.GetByReceiverIDsAndVerificationField(ctx, dbTx, []string{receivers[0].ID, receivers[1].ID, receivers[2].ID}, VerificationTypeDateOfBirth)
		require.NoError(t, err)
		assertEqualVerifications(t, smsInstructions, receiverVerifications, receivers)

		// Verify ReceiverWallets
		receiverWallets, err := di.receiverWalletModel.GetByReceiverIDsAndWalletID(ctx, dbTx, []string{receivers[0].ID, receivers[1].ID, receivers[2].ID}, wallet.ID)
		require.NoError(t, err)
		assert.Len(t, receiverWallets, len(receivers))

		for _, receiverWallet := range receiverWallets {
			assert.Equal(t, wallet.ID, receiverWallet.Wallet.ID)
			assert.Equal(t, DraftReceiversWalletStatus, receiverWallet.Status)
		}

		// Verify Payments
		actualPayments := GetPaymentsByDisbursementID(t, ctx, dbTx, disbursement.ID)
		assert.Equal(t, expectedPayments, actualPayments)

		actualExternalPaymentIDs := GetExternalPaymentIDsByDisbursementID(t, ctx, dbTx, disbursement.ID)
		assert.Equal(t, expectedExternalPaymentIDs, actualExternalPaymentIDs)

		// Verify Disbursement
		actualDisbursement, err := di.disbursementModel.Get(ctx, dbTx, disbursement.ID)
		require.NoError(t, err)
		require.Equal(t, ReadyDisbursementStatus, actualDisbursement.Status)
		require.Equal(t, disbursementUpdate.FileContent, actualDisbursement.FileContent)
		require.Equal(t, disbursementUpdate.FileName, actualDisbursement.FileName)
	})

	t.Run("success - email instructions", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       emailInstructions,
			Disbursement:       emailDisbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.NoError(t, err)

		// Verify Receivers
		receivers, err := di.receiverModel.GetByContacts(ctx, dbTx, emailInstruction1.Email, emailInstruction2.Email, emailInstruction3.Email)
		require.NoError(t, err)
		assert.Len(t, receivers, len(expectedEmails))
		for _, actual := range receivers {
			assert.Empty(t, actual.PhoneNumber)
			assert.Contains(t, expectedEmails, actual.Email)
			assert.Contains(t, expectedExternalIDs, actual.ExternalID)
		}
	})

	t.Run("failure - email instructions without email fields", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       smsInstructions,
			Disbursement:       emailDisbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.ErrorContains(t, err, "has no contact information for contact type EMAIL")
	})

	t.Run("failure - email instructions with email and phone fields", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		emailAndSMSInstructions := []*DisbursementInstruction{
			{
				Phone:             "+380-12-345-671",
				Email:             "receiver1@stellar.org",
				Amount:            "100.01",
				ID:                "123456781",
				VerificationValue: "1990-01-01",
			},
		}

		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       emailAndSMSInstructions,
			Disbursement:       disbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		errorMsg := "processing receivers: resolving contact information for instruction with ID %s: phone and email are both provided"
		assert.ErrorContains(t, err, fmt.Sprintf(errorMsg, emailAndSMSInstructions[0].ID))
	})

	t.Run("success - Not confirmed Verification Value updated", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		// process instructions for the first time
		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       smsInstructions,
			Disbursement:       disbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.NoError(t, err)

		smsInstruction1.VerificationValue = "1990-01-04"
		err = di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       smsInstructions,
			Disbursement:       disbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.NoError(t, err)

		// Verify Receivers
		receivers, err := di.receiverModel.GetByContacts(ctx, dbTx, smsInstruction1.Phone, smsInstruction2.Phone, smsInstruction3.Phone)
		require.NoError(t, err)
		assertEqualReceivers(t, expectedPhoneNumbers, expectedExternalIDs, receivers)

		// Verify ReceiverVerifications
		receiverVerifications, err := di.receiverVerificationModel.GetByReceiverIDsAndVerificationField(ctx, dbTx, []string{receivers[0].ID, receivers[1].ID, receivers[2].ID}, VerificationTypeDateOfBirth)
		require.NoError(t, err)
		assertEqualVerifications(t, smsInstructions, receiverVerifications, receivers)

		// Verify Disbursement
		actualDisbursement, err := di.disbursementModel.Get(ctx, dbTx, disbursement.ID)
		require.NoError(t, err)
		require.Equal(t, ReadyDisbursementStatus, actualDisbursement.Status)
		require.Equal(t, disbursementUpdate.FileContent, actualDisbursement.FileContent)
		require.Equal(t, disbursementUpdate.FileName, actualDisbursement.FileName)
	})

	// Overwriting an unconfirmed verification is how a re-upload corrects a typo, but it is also a way
	// to rewrite the KYC answer of a receiver belonging to another distribution account. Uploads may
	// only overwrite receivers their own account can already reach.
	t.Run("failure - unconfirmed verification of another distribution account's receiver", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		var otherWalletID string
		require.NoError(t, dbTx.GetContext(ctx, &otherWalletID, `
			INSERT INTO distribution_wallets (name, distribution_account_type)
			VALUES ('instr-other-account', 'DISTRIBUTION_ACCOUNT.STELLAR.DB_VAULT') RETURNING id`))

		foreignReceiver := CreateReceiverFixture(t, ctx, dbTx, &Receiver{
			PhoneNumber:    smsInstruction1.Phone,
			SourceWalletID: otherWalletID,
		})
		CreateReceiverVerificationFixture(t, ctx, dbTx, ReceiverVerificationInsert{
			ReceiverID:        foreignReceiver.ID,
			VerificationField: VerificationTypeDateOfBirth,
			VerificationValue: "1985-05-05",
		})

		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       smsInstructions,
			Disbursement:       disbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.ErrorIs(t, err, ErrReceiverVerificationMismatch)

		verifications, getErr := di.receiverVerificationModel.GetByReceiverIDsAndVerificationField(ctx, dbTx, []string{foreignReceiver.ID}, VerificationTypeDateOfBirth)
		require.NoError(t, getErr)
		require.Len(t, verifications, 1)
		assert.True(t, CompareVerificationValue(verifications[0].HashedValue, "1985-05-05"), "the stored KYC answer must survive")
	})

	t.Run("success - existing receiver wallet", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		// New instructions
		readyDisbursement := CreateDisbursementFixture(t, ctx, dbTx, &DisbursementModel{dbConnectionPool: dbConnectionPool}, &Disbursement{
			Name:   "readyDisbursement",
			Wallet: wallet,
			Asset:  asset,
			Status: ReadyDisbursementStatus,
		})

		newInstruction1 := DisbursementInstruction{
			Phone:             "+380-12-345-674",
			Amount:            "100.04",
			ID:                "123456784",
			VerificationValue: "1990-01-04",
		}

		newInstruction2 := DisbursementInstruction{
			Phone:             "+380-12-345-675",
			Amount:            "100.05",
			ID:                "123456785",
			VerificationValue: "1990-01-05",
		}

		newInstruction3 := DisbursementInstruction{
			Phone:             "+380-12-345-676",
			Amount:            "100.06",
			ID:                "123456786",
			VerificationValue: "1990-01-06",
		}
		newInstructions := []*DisbursementInstruction{&newInstruction1, &newInstruction2, &newInstruction3}
		newExpectedPhoneNumbers := []string{newInstruction1.Phone, newInstruction2.Phone, newInstruction3.Phone}
		newExpectedExternalIDs := []string{newInstruction1.ID, newInstruction2.ID, newInstruction3.ID}

		readyDisbursementUpdate := &DisbursementUpdate{
			ID:          readyDisbursement.ID,
			FileName:    "newInstructions.csv",
			FileContent: CreateInstructionsFixture(t, newInstructions),
		}

		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       newInstructions,
			Disbursement:       readyDisbursement,
			DisbursementUpdate: readyDisbursementUpdate,
		})
		require.NoError(t, err)

		receivers, err := di.receiverModel.GetByContacts(ctx, dbTx, newInstruction1.Phone, newInstruction2.Phone, newInstruction3.Phone)
		require.NoError(t, err)
		assertEqualReceivers(t, newExpectedPhoneNumbers, newExpectedExternalIDs, receivers)

		receiverWallets, err := di.receiverWalletModel.GetByReceiverIDsAndWalletID(ctx, dbTx, []string{receivers[0].ID, receivers[1].ID, receivers[2].ID}, wallet.ID)
		require.NoError(t, err)

		// Set invitation_sent_at = NOW()
		for _, receiverWallet := range receiverWallets {
			result, updateErr := dbTx.ExecContext(ctx, "UPDATE receiver_wallets SET invitation_sent_at = NOW() WHERE id = $1", receiverWallet.ID)
			require.NoError(t, updateErr)
			updatedRowsAffected, rowsErr := result.RowsAffected()
			require.NoError(t, rowsErr)
			assert.Equal(t, int64(1), updatedRowsAffected)
		}

		// Update Receiver Waller Status to Ready
		err = di.receiverWalletModel.UpdateStatusByDisbursementID(ctx, dbTx, readyDisbursement.ID, DraftReceiversWalletStatus, ReadyReceiversWalletStatus)
		require.NoError(t, err)

		// receivers[2] - Update Receiver Waller Status to Registered
		result, err := dbTx.ExecContext(ctx, "UPDATE receiver_wallets SET status = $1 WHERE receiver_id = $2", RegisteredReceiversWalletStatus, receivers[2].ID)
		require.NoError(t, err)
		updatedRowsAffected, err := result.RowsAffected()
		require.NoError(t, err)
		assert.Equal(t, int64(1), updatedRowsAffected)

		receiverWallets, err = di.receiverWalletModel.GetByReceiverIDsAndWalletID(ctx, dbTx, []string{receivers[0].ID, receivers[1].ID, receivers[2].ID}, wallet.ID)
		require.NoError(t, err)
		for _, receiverWallet := range receiverWallets {
			assert.Equal(t, wallet.ID, receiverWallet.Wallet.ID)
			assert.NotNil(t, receiverWallet.InvitationSentAt)
		}

		err = di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       newInstructions,
			Disbursement:       readyDisbursement,
			DisbursementUpdate: readyDisbursementUpdate,
		})
		require.NoError(t, err)

		// Verify ReceiverWallets
		receiverWallets, err = di.receiverWalletModel.GetByReceiverIDsAndWalletID(ctx, dbTx, []string{receivers[0].ID, receivers[1].ID}, wallet.ID)
		require.NoError(t, err)
		assert.Len(t, receiverWallets, 2)
		for _, receiverWallet := range receiverWallets {
			assert.Equal(t, ReadyReceiversWalletStatus, receiverWallet.Status)
			assert.Nil(t, receiverWallet.InvitationSentAt)
		}

		receiverWallets, err = di.receiverWalletModel.GetByReceiverIDsAndWalletID(ctx, dbTx, []string{receivers[2].ID}, wallet.ID)
		require.NoError(t, err)
		assert.Len(t, receiverWallets, 1)
		assert.Equal(t, RegisteredReceiversWalletStatus, receiverWallets[0].Status)
		assert.NotNil(t, receiverWallets[0].InvitationSentAt)
	})

	t.Run("failure - Confirmed Verification Value not matching", func(t *testing.T) {
		defer cleanup()
		dbTx := testutils.BeginTxWithRollback(t, ctx, dbConnectionPool)

		// process instructions for the first time
		err := di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       smsInstructions,
			Disbursement:       disbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.NoError(t, err)

		receivers, err := di.receiverModel.GetByContacts(ctx, dbTx, smsInstruction1.Phone, smsInstruction2.Phone, smsInstruction3.Phone)
		require.Len(t, receivers, 3)
		require.NoError(t, err)
		receiversMap := make(map[string]*Receiver)
		for _, receiver := range receivers {
			receiversMap[receiver.PhoneNumber] = receiver
		}

		// confirm a verification
		ConfirmVerificationForRecipient(t, ctx, dbTx, receiversMap[smsInstruction3.Phone].ID)

		// process instructions with mismatched verification values
		smsInstruction3.VerificationValue = "1990-01-07"
		err = di.ProcessAll(ctx, dbTx, DisbursementInstructionsOpts{
			UserID:             "user-id",
			Instructions:       smsInstructions,
			Disbursement:       disbursement,
			DisbursementUpdate: disbursementUpdate,
		})
		require.Error(t, err)
		assert.EqualError(t, err, "processing receiver verifications: receiver verification mismatch: receiver verification for +380-12-345-673 doesn't match. Check instruction with ID 123456783")
	})
}

func assertEqualReceivers(t *testing.T, expectedPhones, expectedExternalIDs []string, actualReceivers []*Receiver) {
	assert.Len(t, actualReceivers, len(expectedPhones))

	for _, actual := range actualReceivers {
		assert.NotNil(t, actual.PhoneNumber)
		assert.Contains(t, expectedPhones, actual.PhoneNumber)
		assert.Contains(t, expectedExternalIDs, actual.ExternalID)
	}
}

func assertEqualVerifications(t *testing.T, expectedInstructions []*DisbursementInstruction, actualVerifications []*ReceiverVerification, receivers []*Receiver) {
	assert.Len(t, actualVerifications, len(expectedInstructions))

	instructionsMap := make(map[string]*DisbursementInstruction)
	for _, instruction := range expectedInstructions {
		instructionsMap[instruction.Phone] = instruction
	}
	phonesByReceiverID := make(map[string]string)
	for _, receiver := range receivers {
		phonesByReceiverID[receiver.ID] = receiver.PhoneNumber
	}

	for _, actual := range actualVerifications {
		instruction := instructionsMap[phonesByReceiverID[actual.ReceiverID]]
		verified := CompareVerificationValue(actual.HashedValue, instruction.VerificationValue)
		assert.True(t, verified)
	}
}

func ConfirmVerificationForRecipient(t *testing.T, ctx context.Context, sqlExec db.SQLExecuter, receiverID string) {
	query := `
		UPDATE
			receiver_verifications
		SET
			confirmed_at = NOW(),
			confirmed_by_id = $1,
			confirmed_by_type = 'RECEIVER'
		WHERE
			receiver_id = $1
		`
	_, err := sqlExec.ExecContext(ctx, query, receiverID)
	require.NoError(t, err)
}

func GetPaymentsByDisbursementID(t *testing.T, ctx context.Context, sqlExec db.SQLExecuter, disbursementID string) []string {
	query := `
		SELECT
			ROUND(p.amount, 2)
		FROM
			payments p
			WHERE p.disbursement_id = $1
		`
	var payments []string
	err := sqlExec.SelectContext(ctx, &payments, query, disbursementID)
	require.NoError(t, err)
	return payments
}

func GetExternalPaymentIDsByDisbursementID(t *testing.T, ctx context.Context, sqlExec db.SQLExecuter, disbursementID string) []string {
	query := `
	SELECT
		p.external_payment_id
	FROM	
		payments p
		WHERE p.disbursement_id = $1
	`
	var externalPaymentIDRefs []sql.NullString
	err := sqlExec.SelectContext(ctx, &externalPaymentIDRefs, query, disbursementID)
	require.NoError(t, err)

	var externalPaymentIDs []string
	for _, v := range externalPaymentIDRefs {
		if v.String != "" {
			externalPaymentIDs = append(externalPaymentIDs, v.String)
		}
	}

	return externalPaymentIDs
}
