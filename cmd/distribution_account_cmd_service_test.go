package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stellar/go-stellar-sdk/clients/horizonclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/protocols/horizon"
	"github.com/stellar/go-stellar-sdk/protocols/horizon/operations"
	"github.com/stellar/go-stellar-sdk/support/log"
	"github.com/stellar/go-stellar-sdk/support/render/problem"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/stellar/stellar-disbursement-platform-backend/db"
	"github.com/stellar/stellar-disbursement-platform-backend/db/dbtest"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/data"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/sdpcontext"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/services"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/services/assets"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/services/mocks"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/engine"
	preconditionsMocks "github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/engine/preconditions/mocks"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/engine/signing"
	sigMocks "github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/engine/signing/mocks"
	tssSvc "github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/services"
	tssStore "github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/store"
	"github.com/stellar/stellar-disbursement-platform-backend/pkg/schema"
	"github.com/stellar/stellar-disbursement-platform-backend/stellar-multitenant/pkg/tenant"
)

func Test_DistAccCmdService_RotateDistributionAccount(t *testing.T) {
	ctx := context.Background()

	dbt := dbtest.Open(t)
	defer dbt.Close()
	dbConnectionPool, err := db.OpenDBConnectionPool(dbt.DSN)
	require.NoError(t, err)
	defer dbConnectionPool.Close()

	models, err := data.NewModels(dbConnectionPool)
	require.NoError(t, err)

	// Create test data
	oldAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	newAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	hostAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())

	// The repair case adopts newAccount, so the vault must hold its key.
	vault := tssStore.NewDBVaultModel(dbConnectionPool)
	require.NoError(t, vault.BatchInsert(ctx, []*tssStore.DBVaultEntry{{PublicKey: newAccount.Address, EncryptedPrivateKey: "encrypted"}}))

	testCases := []struct {
		name       string
		setupMocks func(
			distAccServiceMock *mocks.MockDistributionAccountService,
			horizonClientMock *horizonclient.MockClient,
			signerRouterMock *sigMocks.MockSignerRouter,
			distAccountResolverMock *sigMocks.MockDistributionAccountResolver,
		)
		expectedError string
	}{
		{
			name: "🎉 successfully rotates distribution account",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
				distAccountResolverMock *sigMocks.MockDistributionAccountResolver,
			) {
				distAccountResolverMock.
					On("DistributionAccountFromContext", mock.Anything).
					Return(oldAccount, nil).
					Once()

				setupAccountCreationMocks(distAccServiceMock, horizonClientMock, signerRouterMock, oldAccount, newAccount)

				signerRouterMock.
					On("Delete", mock.Anything, oldAccount).
					Return(nil).
					Once()
			},
			expectedError: "",
		},
		{
			name: "🎉 finishes an earlier rotation whose merge already executed",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
				distAccountResolverMock *sigMocks.MockDistributionAccountResolver,
			) {
				distAccountResolverMock.
					On("DistributionAccountFromContext", mock.Anything).
					Return(oldAccount, nil).
					Once()

				const mergeTx = "49f32e5e4f7f8df133be6235679517df1f138d254ca6c4c9f0c9298395b0d8d9"
				merge := operations.AccountMerge{Base: operations.Base{TransactionHash: mergeTx}, Account: oldAccount.Address, Into: newAccount.Address}
				history, txOps := operations.OperationsPage{}, operations.OperationsPage{}
				history.Embedded.Records = []operations.Operation{merge}
				txOps.Embedded.Records = []operations.Operation{operations.CreateAccount{Funder: oldAccount.Address, Account: newAccount.Address}, merge}
				horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{AccountID: oldAccount.Address}).
					Return(horizon.Account{}, horizonclient.Error{Problem: problem.P{Type: "https://stellar.org/horizon-errors/not_found", Status: http.StatusNotFound}}).
					Once()
				horizonClientMock.On("Operations", horizonclient.OperationRequest{ForAccount: oldAccount.Address, Order: horizonclient.OrderDesc, Limit: 200}).
					Return(history, nil).
					Once()
				horizonClientMock.On("Operations", horizonclient.OperationRequest{ForTransaction: mergeTx, Limit: 200}).
					Return(txOps, nil).
					Once()

				// No BatchInsert: the repair creates no key, it only deletes the old one.
				signerRouterMock.
					On("Delete", mock.Anything, oldAccount).
					Return(nil).
					Once()
			},
			expectedError: "",
		},
		{
			name: "refuses to adopt an account whose key is not in the vault",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
				distAccountResolverMock *sigMocks.MockDistributionAccountResolver,
			) {
				distAccountResolverMock.
					On("DistributionAccountFromContext", mock.Anything).
					Return(oldAccount, nil).
					Once()

				// The exposed old key moved the funds into an account this SDP never created a key for.
				const mergeTx = "18fa839a3c4a4ad4184f0e53de8163959f38adf98d36797a5200775ae42a9b61"
				attackerAccount := keypair.MustRandom().Address()
				merge := operations.AccountMerge{Base: operations.Base{TransactionHash: mergeTx}, Account: oldAccount.Address, Into: attackerAccount}
				history, txOps := operations.OperationsPage{}, operations.OperationsPage{}
				history.Embedded.Records = []operations.Operation{merge}
				txOps.Embedded.Records = []operations.Operation{operations.CreateAccount{Funder: oldAccount.Address, Account: attackerAccount}, merge}
				horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{AccountID: oldAccount.Address}).
					Return(horizon.Account{}, horizonclient.Error{Problem: problem.P{Type: "https://stellar.org/horizon-errors/not_found", Status: http.StatusNotFound}}).
					Once()
				horizonClientMock.On("Operations", horizonclient.OperationRequest{ForAccount: oldAccount.Address, Order: horizonclient.OrderDesc, Limit: 200}).
					Return(history, nil).
					Once()
				horizonClientMock.On("Operations", horizonclient.OperationRequest{ForTransaction: mergeTx, Limit: 200}).
					Return(txOps, nil).
					Once()
			},
			expectedError: "could not be loaded, so nothing was changed",
		},
		{
			name: "fails when distribution account resolver returns error",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
				distAccountResolverMock *sigMocks.MockDistributionAccountResolver,
			) {
				distAccountResolverMock.
					On("DistributionAccountFromContext", mock.Anything).
					Return(schema.TransactionAccount{}, fmt.Errorf("account resolver error")).
					Once()
			},
			expectedError: "getting distribution account: account resolver error",
		},
		{
			name: "fails when distribution account is not a Stellar DB Vault account",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
				distAccountResolverMock *sigMocks.MockDistributionAccountResolver,
			) {
				nonStellarDBVaultAccount := oldAccount
				nonStellarDBVaultAccount.Type = schema.DistributionAccountStellarEnv

				distAccountResolverMock.
					On("DistributionAccountFromContext", mock.Anything).
					Return(nonStellarDBVaultAccount, nil).
					Once()
			},
			expectedError: "distribution account rotation is only supported for Stellar DB Vault accounts",
		},
		{
			name: "fails when createNewStellarAccountFromAccount returns error",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
				distAccountResolverMock *sigMocks.MockDistributionAccountResolver,
			) {
				distAccountResolverMock.
					On("DistributionAccountFromContext", mock.Anything).
					Return(oldAccount, nil).
					Once()

				horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{AccountID: oldAccount.Address}).
					Return(horizon.Account{AccountID: oldAccount.Address}, nil).
					Once()
				distAccServiceMock.
					On("GetBalances", mock.Anything, &oldAccount).
					Return(map[data.Asset]decimal.Decimal{}, nil).
					Once()
				signerRouterMock.
					On("BatchInsert", mock.Anything, schema.DistributionAccountStellarDBVault, 1).
					Return(nil, fmt.Errorf("batch insert error")).
					Once()
			},
			expectedError: "creating new account: inserting new account: batch insert error",
		},
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup mocks
			distAccServiceMock := mocks.NewMockDistributionAccountService(t)
			ledgerTrackerMock := preconditionsMocks.NewMockLedgerNumberTracker(t)
			horizonClientMock := &horizonclient.MockClient{}
			signatureServiceMock, signerRouterMock, distAccResolverMock := signing.NewMockSignatureService(t)

			ledgerTrackerMock.
				On("GetLedgerBounds").
				Return(&txnbuild.LedgerBounds{MinLedger: 100, MaxLedger: 200}, nil).
				Maybe()
			distAccResolverMock.On("HostDistributionAccount").
				Return(hostAccount).
				Maybe()

			submitterEngine := engine.SubmitterEngine{
				HorizonClient:       horizonClientMock,
				LedgerNumberTracker: ledgerTrackerMock,
				SignatureService:    signatureServiceMock,
				MaxBaseFee:          150,
			}

			tc.setupMocks(
				distAccServiceMock,
				horizonClientMock,
				signerRouterMock,
				distAccResolverMock,
			)

			// Create the service under test
			tenantManager := tenant.NewManager(tenant.WithDatabase(dbConnectionPool))
			testTenant := tenant.CreateTenantFixture(t, ctx, dbConnectionPool, fmt.Sprintf("tenant-%d", i), oldAccount.Address)
			ctx = sdpcontext.SetTenantInContext(ctx, testTenant)

			service := DistributionAccountService{
				distAccService:             distAccServiceMock,
				submitterEngine:            submitterEngine,
				tenantManager:              tenantManager,
				maxBaseFee:                 100,
				nativeAssetBootstrapAmount: 5,
				models:                     models,
				vault:                      vault,
			}

			// Call the method
			distAccCmdService := DistAccCmdService{}
			rotateErr := distAccCmdService.RotateDistributionAccount(ctx, service)

			// Assert expectations
			if tc.expectedError != "" {
				require.Error(t, rotateErr)
				assert.Contains(t, rotateErr.Error(), tc.expectedError)
				updatedTenant, tntErr := tenantManager.GetTenantByID(ctx, testTenant.ID)
				require.NoError(t, tntErr)
				assert.Equal(t, oldAccount.Address, *updatedTenant.DistributionAccountAddress)
			} else {
				require.NoError(t, rotateErr)
				updatedTenant, tntErr := tenantManager.GetTenantByID(ctx, testTenant.ID)
				require.NoError(t, tntErr)
				assert.Equal(t, newAccount.Address, *updatedTenant.DistributionAccountAddress)

				// The default distribution wallet row must move with the tenant: leaving it on
				// the merged-away account is the bug this rotation path used to have.
				defaultWallet, dwErr := models.DistributionWallets.GetDefault(ctx, dbConnectionPool)
				require.NoError(t, dwErr)
				require.NotNil(t, defaultWallet.Address)
				assert.Equal(t, newAccount.Address, *defaultWallet.Address)
			}

			horizonClientMock.AssertExpectations(t)
		})
	}
}

func Test_DistributionAccountService_rotateDefaultAccount_bridge(t *testing.T) {
	ctx := context.Background()
	dbt := dbtest.Open(t)
	defer dbt.Close()
	dbConnectionPool, err := db.OpenDBConnectionPool(dbt.DSN)
	require.NoError(t, err)
	defer dbConnectionPool.Close()
	models, err := data.NewModels(dbConnectionPool)
	require.NoError(t, err)

	oldAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	newAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	hostAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())

	testCases := []struct {
		name          string
		noBridge      bool
		deleteErr     error
		redirectErr   error
		expectedError string
	}{
		{name: "redirects the virtual account to the new account"},
		{
			name:          "redirects the virtual account even when deleting the old key fails",
			deleteErr:     errors.New("record not found"),
			expectedError: "from the vault failed: record not found",
		},
		{
			name:          "warns when Bridge isn't configured for the command",
			noBridge:      true,
			expectedError: "rotation completed, but the Bridge on-ramp was not redirected because Bridge isn't configured for this command",
		},
		{
			name:          "warns when the redirect fails",
			redirectErr:   errors.New("bridge down"),
			expectedError: "rotation completed, but the Bridge on-ramp could not be redirected to the new account (see the log)",
		},
	}

	for i, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			data.CleanupBridgeIntegration(t, ctx, dbConnectionPool)
			_, err := dbConnectionPool.ExecContext(ctx, `
				INSERT INTO bridge_integration (
					status, kyc_link_id, customer_id, opted_in_by, opted_in_at,
					virtual_account_id, virtual_account_created_by, virtual_account_created_at
				) VALUES (
					'READY_FOR_DEPOSIT', 'kyc-link-123', 'customer-123', 'user-123', NOW(),
					'va-123', 'user-123', NOW()
				)`)
			require.NoError(t, err)

			distAccServiceMock := mocks.NewMockDistributionAccountService(t)
			ledgerTrackerMock := preconditionsMocks.NewMockLedgerNumberTracker(t)
			horizonClientMock := &horizonclient.MockClient{}
			signatureServiceMock, signerRouterMock, distAccResolverMock := signing.NewMockSignatureService(t)
			ledgerTrackerMock.On("GetLedgerBounds").Return(&txnbuild.LedgerBounds{MinLedger: 100, MaxLedger: 200}, nil).Maybe()
			distAccResolverMock.On("HostDistributionAccount").Return(hostAccount).Maybe()
			distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(oldAccount, nil).Once()
			setupAccountCreationMocks(distAccServiceMock, horizonClientMock, signerRouterMock, oldAccount, newAccount)
			signerRouterMock.On("Delete", mock.Anything, oldAccount).Return(tc.deleteErr).Once()

			var bridgeOnRamp services.BridgeOnRamp
			if !tc.noBridge {
				bridgeOnRampMock := mocks.NewMockBridgeOnRamp(t)
				bridgeOnRampMock.On("RedirectVirtualAccount", mock.Anything, "customer-123", "va-123", newAccount).Return(tc.redirectErr).Once()
				bridgeOnRamp = bridgeOnRampMock
			}

			testTenant := tenant.CreateTenantFixture(t, ctx, dbConnectionPool, fmt.Sprintf("bridge-tenant-%d", i), oldAccount.Address)
			service := DistributionAccountService{
				distAccService: distAccServiceMock,
				submitterEngine: engine.SubmitterEngine{
					HorizonClient:       horizonClientMock,
					LedgerNumberTracker: ledgerTrackerMock,
					SignatureService:    signatureServiceMock,
					MaxBaseFee:          150,
				},
				tenantManager:              tenant.NewManager(tenant.WithDatabase(dbConnectionPool)),
				maxBaseFee:                 100,
				nativeAssetBootstrapAmount: 5,
				models:                     models,
				bridgeOnRamp:               bridgeOnRamp,
			}

			rotateErr := (&DistAccCmdService{}).RotateDistributionAccount(sdpcontext.SetTenantInContext(ctx, testTenant), service)
			if tc.expectedError == "" {
				require.NoError(t, rotateErr)
			} else {
				require.ErrorContains(t, rotateErr, tc.expectedError)
			}
			horizonClientMock.AssertExpectations(t)
		})
	}
}

func setupAccountCreationMocks(
	distAccServiceMock *mocks.MockDistributionAccountService,
	horizonClientMock *horizonclient.MockClient,
	signerRouterMock *sigMocks.MockSignerRouter,
	oldAccount, newAccount schema.TransactionAccount,
) {
	assetUSDC := data.Asset{
		Code:   assets.USDCAssetCode,
		Issuer: assets.USDCAssetIssuerTestnet,
	}

	signerRouterMock.
		On("BatchInsert", mock.Anything, schema.DistributionAccountStellarDBVault, 1).
		Return([]schema.TransactionAccount{newAccount}, nil).
		Once()

	balances := map[data.Asset]decimal.Decimal{
		assetUSDC: decimal.NewFromFloat(10.0),
	}

	distAccServiceMock.
		On("GetBalances", mock.Anything, &oldAccount).
		Return(balances, nil).
		Once()

	horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{
		AccountID: oldAccount.Address,
	}).Return(horizon.Account{
		AccountID: oldAccount.Address,
		Sequence:  100,
	}, nil)

	var capturedTx *txnbuild.Transaction
	signerRouterMock.
		On("SignStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.Transaction"), oldAccount, newAccount).
		Run(func(args mock.Arguments) {
			capturedTx = args.Get(1).(*txnbuild.Transaction)
		}).
		Return(func(ctx context.Context, tx *txnbuild.Transaction, accounts ...schema.TransactionAccount) *txnbuild.Transaction {
			return capturedTx
		}, nil).
		Once()

	signerRouterMock.
		On("SignFeeBumpStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.FeeBumpTransaction"), mock.Anything).
		Return(func(_ context.Context, tx *txnbuild.FeeBumpTransaction, _ ...schema.TransactionAccount) *txnbuild.FeeBumpTransaction {
			return tx
		}, nil).
		Once()

	horizonClientMock.On("SubmitFeeBumpTransactionWithOptions",
		mock.AnythingOfType("*txnbuild.FeeBumpTransaction"),
		horizonclient.SubmitTxOpts{SkipMemoRequiredCheck: true},
	).Return(horizon.Transaction{}, nil)
}

func Test_distributionAccountService_createNewStellarAccountFromAccount(t *testing.T) {
	ctx := context.Background()

	// Create test data (accounts)
	oldAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	newAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	hostAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())

	assetUSDC := data.Asset{
		Code:   assets.USDCAssetCode,
		Issuer: assets.USDCAssetIssuerTestnet,
	}

	// Setup common mock functions
	setupSuccessfulBatchInsert := func(signerRouterMock *sigMocks.MockSignerRouter) {
		signerRouterMock.
			On("BatchInsert", mock.Anything, schema.DistributionAccountStellarDBVault, 1).
			Return([]schema.TransactionAccount{newAccount}, nil).
			Once()
	}

	setupBasicBalances := func(distAccServiceMock *mocks.MockDistributionAccountService) {
		balances := map[data.Asset]decimal.Decimal{
			assetUSDC: decimal.NewFromFloat(10.0),
		}
		distAccServiceMock.
			On("GetBalances", mock.Anything, &oldAccount).
			Return(balances, nil).
			Once()
	}

	setupMultipleAssetBalances := func(distAccServiceMock *mocks.MockDistributionAccountService) {
		assetEURO := data.Asset{
			Code:   "EUROC",
			Issuer: "GB3Q6QDZYTHWT7E5PVS3W7FUT5GVAFC5KSZFFLPU25GO7VTC3NM2ZTVO",
		}
		nativeAsset := data.Asset{
			Code:   "XLM",
			Issuer: "",
		}

		balances := map[data.Asset]decimal.Decimal{
			assetUSDC:   decimal.NewFromFloat(10.0),
			assetEURO:   decimal.NewFromFloat(15.0),
			nativeAsset: decimal.NewFromFloat(20.0),
		}
		distAccServiceMock.
			On("GetBalances", mock.Anything, &oldAccount).
			Return(balances, nil).
			Once()
	}

	setupAccountDetail := func(horizonClientMock *horizonclient.MockClient) {
		horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{
			AccountID: oldAccount.Address,
		}).Return(horizon.Account{
			AccountID: oldAccount.Address,
			Sequence:  100,
		}, nil)
	}

	setupSuccessfulSigning := func(signerRouterMock *sigMocks.MockSignerRouter, checkOperations func(*txnbuild.Transaction)) {
		var capturedTx *txnbuild.Transaction
		signerRouterMock.
			On("SignStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.Transaction"), oldAccount, newAccount).
			Run(func(args mock.Arguments) {
				capturedTx = args.Get(1).(*txnbuild.Transaction)
				require.NotNil(t, capturedTx)
				if checkOperations != nil {
					checkOperations(capturedTx)
				}
			}).
			Return(func(ctx context.Context, tx *txnbuild.Transaction, accounts ...schema.TransactionAccount) *txnbuild.Transaction {
				return capturedTx
			}, nil).
			Once()
	}

	setupFeeBumpSigning := func(signerRouterMock *sigMocks.MockSignerRouter) {
		signerRouterMock.On("SignFeeBumpStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.FeeBumpTransaction"), hostAccount).
			Return(func(_ context.Context, tx *txnbuild.FeeBumpTransaction, _ ...schema.TransactionAccount) *txnbuild.FeeBumpTransaction {
				return tx
			}, nil).
			Once()
	}

	setupTransactionSubmission := func(horizonClientMock *horizonclient.MockClient, err error) {
		horizonClientMock.On("SubmitFeeBumpTransactionWithOptions",
			mock.AnythingOfType("*txnbuild.FeeBumpTransaction"),
			horizonclient.SubmitTxOpts{SkipMemoRequiredCheck: true},
		).Return(horizon.Transaction{}, err)
	}

	setupTimeoutThenLookup := func(horizonClientMock *horizonclient.MockClient, tx horizon.Transaction, err error) {
		setupTransactionSubmission(horizonClientMock, horizonclient.Error{Problem: problem.P{Status: http.StatusGatewayTimeout}})
		horizonClientMock.On("TransactionDetail", mock.AnythingOfType("string")).Return(tx, err)
	}

	testCases := []struct {
		name       string
		setupMocks func(
			distAccServiceMock *mocks.MockDistributionAccountService,
			horizonClientMock *horizonclient.MockClient,
			signerRouterMock *sigMocks.MockSignerRouter,
		)
		expectedError      string
		expectedNewAccount *schema.TransactionAccount
	}{
		{
			name: "🎉 successfully creates new account and transfers assets",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)
				setupSuccessfulSigning(signerRouterMock, nil)
				setupFeeBumpSigning(signerRouterMock)
				setupTransactionSubmission(horizonClientMock, nil)
			},
			expectedError:      "",
			expectedNewAccount: &newAccount,
		},
		{
			name: "🎉 successfully handles multiple assets",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupMultipleAssetBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)
				setupSuccessfulSigning(signerRouterMock, func(tx *txnbuild.Transaction) {
					assert.Equal(t, 8, len(tx.Operations()))
				})
				setupFeeBumpSigning(signerRouterMock)
				setupTransactionSubmission(horizonClientMock, nil)
			},
			expectedError:      "",
			expectedNewAccount: &newAccount,
		},
		{
			name: "fails when BatchInsert returns an error",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupBasicBalances(distAccServiceMock)
				signerRouterMock.
					On("BatchInsert", mock.Anything, schema.DistributionAccountStellarDBVault, 1).
					Return(nil, fmt.Errorf("connection error")).
					Once()
			},
			expectedError:      "inserting new account: connection error",
			expectedNewAccount: nil,
		},
		{
			name: "fails when BatchInsert returns no accounts",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupBasicBalances(distAccServiceMock)
				signerRouterMock.
					On("BatchInsert", mock.Anything, schema.DistributionAccountStellarDBVault, 1).
					Return([]schema.TransactionAccount{}, nil).
					Once()
			},
			expectedError:      "expected 1 new account, got 0",
			expectedNewAccount: nil,
		},
		{
			name: "fails when GetBalances returns an error",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				distAccServiceMock.
					On("GetBalances", mock.Anything, &oldAccount).
					Return(nil, fmt.Errorf("failed to fetch balances")).
					Once()
			},
			expectedError:      "getting old account balances: failed to fetch balances",
			expectedNewAccount: nil,
		},
		{
			name: "fails when AccountDetail returns an error",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)

				horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{
					AccountID: oldAccount.Address,
				}).Return(horizon.Account{}, fmt.Errorf("horizon error")).Once()
				signerRouterMock.On("Delete", mock.Anything, newAccount).Return(nil).Once()
			},
			expectedError:      "building and signing transaction: refreshing old account details: horizon error",
			expectedNewAccount: nil,
		},
		{
			name: "fails when SignStellarTransaction returns an error",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)

				signerRouterMock.
					On("SignStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.Transaction"), oldAccount, newAccount).
					Return(nil, fmt.Errorf("signing error")).
					Once()
				signerRouterMock.On("Delete", mock.Anything, newAccount).Return(nil).Once()
			},
			expectedError:      "building and signing transaction: signing transfer transaction: signing error",
			expectedNewAccount: nil,
		},
		{
			name: "fails when SignFeeBumpStellarTransaction returns an error",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)
				setupSuccessfulSigning(signerRouterMock, nil)

				signerRouterMock.On("SignFeeBumpStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.FeeBumpTransaction"), hostAccount).
					Return(nil, fmt.Errorf("fee bump signing error")).
					Once()
				signerRouterMock.On("Delete", mock.Anything, newAccount).Return(nil).Once()
			},
			expectedError:      "building and signing transaction: signing fee bump transaction with host account",
			expectedNewAccount: nil,
		},
		{
			name: "fails when Horizon refuses the transaction",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)
				setupSuccessfulSigning(signerRouterMock, nil)
				setupFeeBumpSigning(signerRouterMock)
				setupTransactionSubmission(horizonClientMock, horizonclient.Error{Problem: problem.P{
					Status: http.StatusBadRequest,
					Extras: map[string]interface{}{"result_codes": map[string]interface{}{"transaction": "tx_failed", "operations": []string{"op_underfunded"}}},
				}})
				signerRouterMock.On("Delete", mock.Anything, newAccount).Return(nil).Once()
			},
			expectedError:      "submitting account migration transaction: not executed, so nothing moved",
			expectedNewAccount: nil,
		},
		{
			name: "🎉 succeeds when Horizon times out but the tx executed",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)
				setupSuccessfulSigning(signerRouterMock, nil)
				setupFeeBumpSigning(signerRouterMock)
				setupTimeoutThenLookup(horizonClientMock, horizon.Transaction{Successful: true, FeeAccount: hostAccount.Address}, nil)
			},
			expectedError:      "",
			expectedNewAccount: &newAccount,
		},
		{
			name: "fails when Horizon times out and the tx failed on the ledger",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)
				setupSuccessfulSigning(signerRouterMock, nil)
				setupFeeBumpSigning(signerRouterMock)
				setupTimeoutThenLookup(horizonClientMock, horizon.Transaction{Successful: false}, nil)
				signerRouterMock.On("Delete", mock.Anything, newAccount).Return(nil).Once()
			},
			expectedError:      "was included but failed, so nothing moved",
			expectedNewAccount: nil,
		},
		{
			name: "fails when Horizon times out and the tx is not found after its last valid ledger",
			setupMocks: func(
				distAccServiceMock *mocks.MockDistributionAccountService,
				horizonClientMock *horizonclient.MockClient,
				signerRouterMock *sigMocks.MockSignerRouter,
			) {
				setupSuccessfulBatchInsert(signerRouterMock)
				setupBasicBalances(distAccServiceMock)
				setupAccountDetail(horizonClientMock)
				setupSuccessfulSigning(signerRouterMock, nil)
				setupFeeBumpSigning(signerRouterMock)
				setupTimeoutThenLookup(horizonClientMock, horizon.Transaction{},
					horizonclient.Error{Problem: problem.P{Type: "https://stellar.org/horizon-errors/not_found", Status: http.StatusNotFound}})
			},
			expectedError:      "was not included by its last valid ledger 200, so nothing moved",
			expectedNewAccount: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup mocks
			distAccServiceMock := mocks.NewMockDistributionAccountService(t)
			ledgerTrackerMock := preconditionsMocks.NewMockLedgerNumberTracker(t)
			horizonClientMock := &horizonclient.MockClient{}
			signatureServiceMock, signerRouterMock, distAccResolverMock := signing.NewMockSignatureService(t)

			submitterEngine := engine.SubmitterEngine{
				HorizonClient:       horizonClientMock,
				LedgerNumberTracker: ledgerTrackerMock,
				SignatureService:    signatureServiceMock,
				MaxBaseFee:          150,
			}

			distAccResolverMock.On("HostDistributionAccount").
				Return(hostAccount).
				Maybe()
			ledgerTrackerMock.
				On("GetLedgerBounds").
				Return(&txnbuild.LedgerBounds{MinLedger: 100, MaxLedger: 200}, nil).
				Maybe()
			ledgerTrackerMock.On("GetLedgerNumber").Return(200, nil).Maybe()

			tc.setupMocks(
				distAccServiceMock,
				horizonClientMock,
				signerRouterMock,
			)

			// Create the service under test
			service := &DistributionAccountService{
				distAccService:             distAccServiceMock,
				submitterEngine:            submitterEngine,
				maxBaseFee:                 100,
				nativeAssetBootstrapAmount: 5,
				reconcileInterval:          time.Millisecond,
				reconcileTimeout:           50 * time.Millisecond,
			}

			// Call the method
			result, err := service.createNewStellarAccountFromAccount(ctx, oldAccount)

			// Assertions
			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedNewAccount, result)
			}

			horizonClientMock.AssertExpectations(t)
		})
	}
}

// reconcileMigrationTx looks up the inner tx hash and gives a verdict only once the ledger settles it: executed, failed
// on the ledger, or not included by its last valid ledger. Anything else is reported as unknown.
func Test_DistributionAccountService_reconcileMigrationTx(t *testing.T) {
	const innerHash = "1ec0a692cf3815df747ab5fc87c7f9ec16388f3b5f9f3c2cc87183ee894aed5f"
	const maxLedger = 200
	hostAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	oldAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	newAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	notFound := horizonclient.Error{Problem: problem.P{Type: "https://stellar.org/horizon-errors/not_found", Status: http.StatusNotFound}}
	unavailable := horizonclient.Error{Problem: problem.P{Status: http.StatusServiceUnavailable}}

	type lookup struct {
		ledger int
		tx     horizon.Transaction
		err    error
	}
	testCases := []struct {
		name            string
		lookups         []lookup // answered in order; the last one repeats
		cancelled       bool
		wantErrContains string
		wantFailed      bool
		wantReplaced    bool
	}{
		{
			name:    "found and successful -> executed",
			lookups: []lookup{{150, horizon.Transaction{Successful: true, FeeAccount: hostAccount.Address}, nil}},
		},
		{
			name:         "found under someone else's fee bump -> executed, warns that it was replaced",
			lookups:      []lookup{{150, horizon.Transaction{Successful: true, FeeAccount: keypair.MustRandom().Address()}, nil}},
			wantReplaced: true,
		},
		{
			name:            "found but failed on the ledger -> nothing moved",
			lookups:         []lookup{{150, horizon.Transaction{Successful: false}, nil}},
			wantErrContains: "was included but failed, so nothing moved",
			wantFailed:      true,
		},
		{
			name: "not found before the last valid ledger, then found -> keeps looking",
			lookups: []lookup{
				{150, horizon.Transaction{}, notFound},
				{160, horizon.Transaction{Successful: true, FeeAccount: hostAccount.Address}, nil},
			},
		},
		{
			name:            "not found once the last valid ledger is ingested -> not included",
			lookups:         []lookup{{150, horizon.Transaction{}, notFound}, {maxLedger, horizon.Transaction{}, notFound}},
			wantErrContains: "was not included by its last valid ledger 200, so nothing moved",
		},
		{
			name:            "lookups keep failing -> unknown after the cap",
			lookups:         []lookup{{maxLedger, horizon.Transaction{}, unavailable}},
			wantErrContains: "could not confirm transaction " + innerHash + " (no answer after",
		},
		{
			name:            "context cancelled -> unknown",
			lookups:         []lookup{{150, horizon.Transaction{}, notFound}},
			cancelled:       true,
			wantErrContains: "context canceled",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}

			ledgerTrackerMock := preconditionsMocks.NewMockLedgerNumberTracker(t)
			horizonClientMock := &horizonclient.MockClient{}
			for i, l := range tc.lookups {
				ledgerCall := ledgerTrackerMock.On("GetLedgerNumber").Return(l.ledger, nil)
				txCall := horizonClientMock.On("TransactionDetail", innerHash).Return(l.tx, l.err)
				if i < len(tc.lookups)-1 {
					ledgerCall.Once()
					txCall.Once()
				}
			}
			signatureServiceMock, _, distAccResolverMock := signing.NewMockSignatureService(t)
			distAccResolverMock.On("HostDistributionAccount").Return(hostAccount).Maybe()

			service := DistributionAccountService{
				submitterEngine: engine.SubmitterEngine{
					HorizonClient:       horizonClientMock,
					LedgerNumberTracker: ledgerTrackerMock,
					SignatureService:    signatureServiceMock,
				},
				reconcileInterval: time.Millisecond,
				reconcileTimeout:  50 * time.Millisecond,
			}

			getEntries := log.DefaultLogger.StartTest(log.WarnLevel)
			err := service.reconcileMigrationTx(ctx, innerHash, maxLedger, oldAccount, newAccount)
			replaced := false
			for _, entry := range getEntries() {
				replaced = replaced || strings.Contains(entry.Message, "the SDP's fee bump was replaced")
			}
			assert.Equal(t, tc.wantReplaced, replaced)
			if tc.wantErrContains == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErrContains)
			}
			assert.Equal(t, tc.wantFailed, errors.Is(err, errMigrationFailed))
			assert.False(t, errors.Is(err, errMigrationNotExecuted), "reconciling reports a failed transaction only as errMigrationFailed")
			horizonClientMock.AssertExpectations(t)
		})
	}
}

// findCompletedRotation adopts the account an earlier run merged the recorded account into only when that run's tx
// created it and this SDP holds its key; anything else is refused with nothing changed.
func Test_DistributionAccountService_findCompletedRotation(t *testing.T) {
	ctx := context.Background()
	recorded := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	destination := keypair.MustRandom().Address()
	const mergeTx = "a549335bc22e2a14fb011657ba44a7b4c44f0cc141f414d59405e4890c238d85"
	notFound := horizonclient.Error{Problem: problem.P{Type: "https://stellar.org/horizon-errors/not_found", Status: http.StatusNotFound}}
	unavailable := horizonclient.Error{Problem: problem.P{Status: http.StatusServiceUnavailable}}

	historyRequest := func(cursor string) horizonclient.OperationRequest {
		return horizonclient.OperationRequest{ForAccount: recorded.Address, Order: horizonclient.OrderDesc, Limit: 200, Cursor: cursor}
	}
	txOpsRequest := horizonclient.OperationRequest{ForTransaction: mergeTx, Limit: 200}
	page := func(records ...operations.Operation) operations.OperationsPage {
		p := operations.OperationsPage{}
		p.Embedded.Records = records
		return p
	}
	// fullPage holds 200 operations that are not a merge out of the recorded account, with paging tokens <prefix>-<i>.
	fullPage := func(prefix string) operations.OperationsPage {
		records := []operations.Operation{operations.AccountMerge{Base: operations.Base{PT: prefix + "-0"}, Account: keypair.MustRandom().Address(), Into: recorded.Address}}
		for i := 1; i < 200; i++ {
			records = append(records, operations.Payment{Base: operations.Base{PT: fmt.Sprintf("%s-%d", prefix, i)}})
		}
		return page(records...)
	}
	merge := operations.AccountMerge{Base: operations.Base{TransactionHash: mergeTx}, Account: recorded.Address, Into: destination}
	create := operations.CreateAccount{Funder: recorded.Address, Account: destination}
	accountGone := func(hc *horizonclient.MockClient) {
		hc.On("AccountDetail", horizonclient.AccountRequest{AccountID: recorded.Address}).Return(horizon.Account{}, notFound).Once()
	}

	testCases := []struct {
		name            string
		setup           func(hc *horizonclient.MockClient)
		holdsKeyErr     error
		wantFound       bool
		wantErrContains string
	}{
		{
			name: "recorded account still exists -> normal rotation",
			setup: func(hc *horizonclient.MockClient) {
				hc.On("AccountDetail", horizonclient.AccountRequest{AccountID: recorded.Address}).Return(horizon.Account{AccountID: recorded.Address}, nil).Once()
			},
		},
		{
			name: "account lookup fails -> nothing changed",
			setup: func(hc *horizonclient.MockClient) {
				hc.On("AccountDetail", horizonclient.AccountRequest{AccountID: recorded.Address}).Return(horizon.Account{}, unavailable).Once()
			},
			wantErrContains: "looking up account",
		},
		{
			name: "no history for the account -> refused",
			setup: func(hc *horizonclient.MockClient) {
				accountGone(hc)
				hc.On("Operations", historyRequest("")).Return(operations.OperationsPage{}, notFound).Once()
			},
			wantErrContains: "was not found and Horizon has no record of it being merged",
		},
		{
			name: "history without a merge out of the account -> refused",
			setup: func(hc *horizonclient.MockClient) {
				accountGone(hc)
				hc.On("Operations", historyRequest("")).Return(page(operations.Payment{}), nil).Once()
			},
			wantErrContains: "was not found and Horizon has no record of it being merged",
		},
		{
			name: "history read fails -> nothing changed",
			setup: func(hc *horizonclient.MockClient) {
				accountGone(hc)
				hc.On("Operations", historyRequest("")).Return(operations.OperationsPage{}, unavailable).Once()
			},
			wantErrContains: "reading the history of account",
		},
		{
			name: "no merge in the first 50 pages -> refused",
			setup: func(hc *horizonclient.MockClient) {
				accountGone(hc)
				cursor := ""
				for i := 0; i < 50; i++ {
					prefix := fmt.Sprintf("p%d", i)
					hc.On("Operations", historyRequest(cursor)).Return(fullPage(prefix), nil).Once()
					cursor = prefix + "-199"
				}
			},
			wantErrContains: "its latest 10000 operations on Horizon include no merge out of it",
		},
		{
			name: "merge tx did not create the destination -> refused",
			setup: func(hc *horizonclient.MockClient) {
				accountGone(hc)
				hc.On("Operations", historyRequest("")).Return(page(merge), nil).Once()
				hc.On("Operations", txOpsRequest).Return(page(merge), nil).Once()
			},
			wantErrContains: "which did not create",
		},
		{
			name: "destination key not held -> refused",
			setup: func(hc *horizonclient.MockClient) {
				accountGone(hc)
				hc.On("Operations", historyRequest("")).Return(page(merge), nil).Once()
				hc.On("Operations", txOpsRequest).Return(page(create, merge), nil).Once()
			},
			holdsKeyErr:     errors.New("record not found"),
			wantErrContains: "could not be loaded, so nothing was changed",
		},
		{
			name: "merge on page 2, behind a merge into the account -> adopts the destination",
			setup: func(hc *horizonclient.MockClient) {
				accountGone(hc)
				hc.On("Operations", historyRequest("")).Return(fullPage("p0"), nil).Once()
				hc.On("Operations", historyRequest("p0-199")).Return(page(operations.Payment{}, merge), nil).Once()
				hc.On("Operations", txOpsRequest).Return(page(create, merge), nil).Once()
			},
			wantFound: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			horizonClientMock := &horizonclient.MockClient{}
			tc.setup(horizonClientMock)
			service := DistributionAccountService{submitterEngine: engine.SubmitterEngine{HorizonClient: horizonClientMock}}
			holdsKey := func(_ context.Context, address string) error {
				assert.Equal(t, destination, address)
				return tc.holdsKeyErr
			}

			adopted, found, err := service.findCompletedRotation(ctx, recorded, holdsKey)
			if tc.wantErrContains == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErrContains)
			}
			assert.Equal(t, tc.wantFound, found)
			if tc.wantFound {
				assert.Equal(t, schema.TransactionAccount{Address: destination, Type: recorded.Type, Status: recorded.Status}, adopted)
			}
			horizonClientMock.AssertExpectations(t)
		})
	}
}

// failingDeleteKeyService wraps a real DistributionWalletKeyService and fails only DeleteKey,
// standing in for a crash between the on-chain merge and the removal of the superseded key.
type failingDeleteKeyService struct {
	tssSvc.DistributionWalletKeyServiceInterface
	err error
}

func (f failingDeleteKeyService) DeleteKey(_ context.Context, _ string) error {
	return f.err
}

// setupWalletMergeMocks primes the merge/submit path for a rotation whose replacement account is
// minted inside the service (so its address is only known once signing is attempted). The minted
// account is written to mintedAddress.
func setupWalletMergeMocks(
	t *testing.T,
	distAccServiceMock *mocks.MockDistributionAccountService,
	horizonClientMock *horizonclient.MockClient,
	signerRouterMock *sigMocks.MockSignerRouter,
	oldAccount schema.TransactionAccount,
	mintedAddress *string,
) {
	t.Helper()

	distAccServiceMock.
		On("GetBalances", mock.Anything, &oldAccount).
		Return(map[data.Asset]decimal.Decimal{
			{Code: assets.USDCAssetCode, Issuer: assets.USDCAssetIssuerTestnet}: decimal.NewFromFloat(10.0),
		}, nil).
		Once()

	horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{
		AccountID: oldAccount.Address,
	}).Return(horizon.Account{
		AccountID: oldAccount.Address,
		Sequence:  100,
	}, nil).Twice()

	var capturedTx *txnbuild.Transaction
	signerRouterMock.
		On("SignStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.Transaction"), oldAccount, mock.AnythingOfType("schema.TransactionAccount")).
		Run(func(args mock.Arguments) {
			capturedTx = args.Get(1).(*txnbuild.Transaction)
			*mintedAddress = args.Get(3).(schema.TransactionAccount).Address
		}).
		Return(func(_ context.Context, _ *txnbuild.Transaction, _ ...schema.TransactionAccount) *txnbuild.Transaction {
			return capturedTx
		}, nil).
		Once()

	signerRouterMock.
		On("SignFeeBumpStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.FeeBumpTransaction"), mock.Anything).
		Return(func(_ context.Context, tx *txnbuild.FeeBumpTransaction, _ ...schema.TransactionAccount) *txnbuild.FeeBumpTransaction {
			return tx
		}, nil).
		Once()

	horizonClientMock.On("SubmitFeeBumpTransactionWithOptions",
		mock.AnythingOfType("*txnbuild.FeeBumpTransaction"),
		horizonclient.SubmitTxOpts{SkipMemoRequiredCheck: true},
	).Return(horizon.Transaction{}, nil).Once()
}

// Test_DistributionAccountService_rotate_multiWallet covers `distribution-account rotate` as a
// multi-wallet operation: the default path must also sync the default wallet row, --wallet-id
// must rotate exactly one non-default wallet through distribution_wallet_keys, and a failure
// after the merge must leave the DB naming an account whose key still exists.
func Test_DistributionAccountService_rotate_multiWallet(t *testing.T) {
	ctx := context.Background()

	dbt := dbtest.Open(t)
	defer dbt.Close()
	dbConnectionPool, err := db.OpenDBConnectionPool(dbt.DSN)
	require.NoError(t, err)
	defer dbConnectionPool.Close()

	models, err := data.NewModels(dbConnectionPool)
	require.NoError(t, err)

	kek := keypair.MustRandom().Seed()
	walletKeyService, err := tssSvc.NewDistributionWalletKeyService(dbConnectionPool, kek)
	require.NoError(t, err)

	hostAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())

	// The tenant's own distribution account, mirrored by the default wallet row.
	tenantAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
	testTenant := tenant.CreateTenantFixture(t, ctx, dbConnectionPool, "rotate-multiwallet", tenantAccount.Address)
	tenantCtx := sdpcontext.SetTenantInContext(ctx, testTenant)
	tenantManager := tenant.NewManager(tenant.WithDatabase(dbConnectionPool))

	defaultWallet, err := models.DistributionWallets.EnsureDefaultWallet(ctx, dbConnectionPool,
		&tenantAccount.Address, schema.DistributionAccountStellarDBVault, schema.AccountStatusActive)
	require.NoError(t, err)

	// seedWallet creates an ACTIVE non-default wallet backed by a key in distribution_wallet_keys,
	// exactly as DistributionWalletManagementService.CreateWallet leaves it.
	seedWallet := func(t *testing.T, name string) (*data.DistributionWallet, string) {
		t.Helper()

		wallet, wErr := models.DistributionWallets.Insert(ctx, dbConnectionPool, data.DistributionWalletInsert{
			Name:        name,
			AccountType: schema.DistributionAccountStellarDBVault,
		})
		require.NoError(t, wErr)

		kp := keypair.MustRandom()
		require.NoError(t, walletKeyService.StoreKey(ctx, kp.Address(), kp.Seed()))

		wallet, wErr = models.DistributionWallets.UpdateAddress(ctx, dbConnectionPool, wallet.ID, kp.Address())
		require.NoError(t, wErr)
		wallet, wErr = models.DistributionWallets.Activate(ctx, dbConnectionPool, wallet.ID)
		require.NoError(t, wErr)

		return wallet, kp.Address()
	}

	newSubmitterEngine := func(t *testing.T) (engine.SubmitterEngine, *horizonclient.MockClient, *sigMocks.MockSignerRouter, *sigMocks.MockDistributionAccountResolver) {
		t.Helper()

		ledgerTrackerMock := preconditionsMocks.NewMockLedgerNumberTracker(t)
		ledgerTrackerMock.On("GetLedgerBounds").
			Return(&txnbuild.LedgerBounds{MinLedger: 100, MaxLedger: 200}, nil).
			Maybe()

		horizonClientMock := &horizonclient.MockClient{}
		signatureServiceMock, signerRouterMock, distAccResolverMock := signing.NewMockSignatureService(t)
		distAccResolverMock.On("HostDistributionAccount").Return(hostAccount).Maybe()

		return engine.SubmitterEngine{
			HorizonClient:       horizonClientMock,
			LedgerNumberTracker: ledgerTrackerMock,
			SignatureService:    signatureServiceMock,
			MaxBaseFee:          150,
		}, horizonClientMock, signerRouterMock, distAccResolverMock
	}

	t.Run("without --wallet-id the default wallet row is synced before the old key is deleted", func(t *testing.T) {
		submitterEngine, horizonClientMock, signerRouterMock, distAccResolverMock := newSubmitterEngine(t)
		distAccServiceMock := mocks.NewMockDistributionAccountService(t)

		rotatedAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
		distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(tenantAccount, nil).Once()
		signerRouterMock.
			On("BatchInsert", mock.Anything, schema.DistributionAccountStellarDBVault, 1).
			Return([]schema.TransactionAccount{rotatedAccount}, nil).
			Once()
		setupWalletMergeMocks(t, distAccServiceMock, horizonClientMock, signerRouterMock, tenantAccount, new(string))

		// The key delete comes after the row sync: asserting the row is already synced when it fails
		// is what pins the ordering requirement.
		signerRouterMock.On("Delete", mock.Anything, tenantAccount).
			Return(fmt.Errorf("vault unavailable")).
			Once()

		service := DistributionAccountService{
			distAccService:             distAccServiceMock,
			submitterEngine:            submitterEngine,
			tenantManager:              tenantManager,
			maxBaseFee:                 100,
			nativeAssetBootstrapAmount: 5,
			models:                     models,
			walletKeyService:           walletKeyService,
		}
		rotateErr := service.rotateDistributionAccount(tenantCtx)
		require.ErrorContains(t, rotateErr, "deleting old account")

		updatedTenant, tErr := tenantManager.GetTenantByID(ctx, testTenant.ID)
		require.NoError(t, tErr)
		assert.Equal(t, rotatedAccount.Address, *updatedTenant.DistributionAccountAddress)

		syncedDefault, dErr := models.DistributionWallets.GetDefault(ctx, dbConnectionPool)
		require.NoError(t, dErr)
		require.NotNil(t, syncedDefault.Address)
		assert.Equal(t, rotatedAccount.Address, *syncedDefault.Address, "default wallet row must be synced before the key delete")
		assert.Equal(t, defaultWallet.ID, syncedDefault.ID)

		horizonClientMock.AssertExpectations(t)
	})

	t.Run("--wallet-id rotates that wallet only, through distribution_wallet_keys", func(t *testing.T) {
		wallet, oldAddress := seedWallet(t, "wallet-rotate-ok")
		oldAccount := schema.TransactionAccount{
			Address: oldAddress,
			Type:    wallet.AccountType,
			Status:  wallet.AccountStatus,
		}
		// The tenant has a Bridge virtual account, yet rotating a non-default wallet must not call Bridge.
		_, insertErr := dbConnectionPool.ExecContext(ctx, `
			INSERT INTO bridge_integration (
				status, kyc_link_id, customer_id, opted_in_by, opted_in_at,
				virtual_account_id, virtual_account_created_by, virtual_account_created_at
			) VALUES (
				'READY_FOR_DEPOSIT', 'kyc-link-123', 'customer-123', 'user-123', NOW(),
				'va-123', 'user-123', NOW()
			)`)
		require.NoError(t, insertErr)
		t.Cleanup(func() { data.CleanupBridgeIntegration(t, ctx, dbConnectionPool) })

		submitterEngine, horizonClientMock, signerRouterMock, distAccResolverMock := newSubmitterEngine(t)
		distAccServiceMock := mocks.NewMockDistributionAccountService(t)

		distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(tenantAccount, nil).Once()
		var mintedAddress string
		setupWalletMergeMocks(t, distAccServiceMock, horizonClientMock, signerRouterMock, oldAccount, &mintedAddress)

		service := DistributionAccountService{
			distAccService:             distAccServiceMock,
			submitterEngine:            submitterEngine,
			tenantManager:              tenantManager,
			maxBaseFee:                 100,
			nativeAssetBootstrapAmount: 5,
			models:                     models,
			walletKeyService:           walletKeyService,
			bridgeOnRamp:               mocks.NewMockBridgeOnRamp(t), // no expectations: any Bridge call fails the test
			walletID:                   wallet.ID,
		}
		require.NoError(t, service.rotateDistributionAccount(tenantCtx))
		require.NotEmpty(t, mintedAddress)
		require.NotEqual(t, oldAddress, mintedAddress)

		// The wallet row points at the freshly minted account.
		rotated, gErr := models.DistributionWallets.Get(ctx, dbConnectionPool, wallet.ID)
		require.NoError(t, gErr)
		require.NotNil(t, rotated.Address)
		assert.Equal(t, mintedAddress, *rotated.Address)
		assert.Equal(t, data.ActiveDistributionWalletStatus, rotated.Status)

		// The replacement key is stored per-wallet under its own DEK, and decrypts to the minted
		// account's seed.
		seed, kErr := walletKeyService.GetPrivateKey(ctx, mintedAddress)
		require.NoError(t, kErr)
		kp, pErr := keypair.ParseFull(seed)
		require.NoError(t, pErr)
		assert.Equal(t, mintedAddress, kp.Address())

		// The superseded key is gone.
		_, kErr = walletKeyService.GetPrivateKey(ctx, oldAddress)
		require.ErrorIs(t, kErr, tssStore.ErrRecordNotFound)

		// Neither the tenant nor the default wallet moved.
		unchangedTenant, tErr := tenantManager.GetTenantByID(ctx, testTenant.ID)
		require.NoError(t, tErr)
		assert.NotEqual(t, mintedAddress, *unchangedTenant.DistributionAccountAddress)
		untouchedDefault, dErr := models.DistributionWallets.GetDefault(ctx, dbConnectionPool)
		require.NoError(t, dErr)
		require.NotNil(t, untouchedDefault.Address)
		assert.NotEqual(t, mintedAddress, *untouchedDefault.Address)

		horizonClientMock.AssertExpectations(t)
	})

	t.Run("a failure between the merge and the key delete leaves the wallet row consistent", func(t *testing.T) {
		wallet, oldAddress := seedWallet(t, "wallet-rotate-crash")
		oldAccount := schema.TransactionAccount{
			Address: oldAddress,
			Type:    wallet.AccountType,
			Status:  wallet.AccountStatus,
		}

		submitterEngine, horizonClientMock, signerRouterMock, distAccResolverMock := newSubmitterEngine(t)
		distAccServiceMock := mocks.NewMockDistributionAccountService(t)

		distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(tenantAccount, nil).Once()
		var mintedAddress string
		setupWalletMergeMocks(t, distAccServiceMock, horizonClientMock, signerRouterMock, oldAccount, &mintedAddress)

		service := DistributionAccountService{
			distAccService:             distAccServiceMock,
			submitterEngine:            submitterEngine,
			tenantManager:              tenantManager,
			maxBaseFee:                 100,
			nativeAssetBootstrapAmount: 5,
			models:                     models,
			walletKeyService: failingDeleteKeyService{
				DistributionWalletKeyServiceInterface: walletKeyService,
				err:                                   fmt.Errorf("key store unavailable"),
			},
			walletID: wallet.ID,
		}
		rotateErr := service.rotateDistributionAccount(tenantCtx)
		require.ErrorContains(t, rotateErr, "deleting old account")
		require.NotEmpty(t, mintedAddress)

		// The row already names the merged-into account, and that account's key is present, so
		// the wallet is still usable and re-running the command is safe.
		rotated, gErr := models.DistributionWallets.Get(ctx, dbConnectionPool, wallet.ID)
		require.NoError(t, gErr)
		require.NotNil(t, rotated.Address)
		assert.Equal(t, mintedAddress, *rotated.Address)

		_, kErr := walletKeyService.GetPrivateKey(ctx, mintedAddress)
		require.NoError(t, kErr)

		// The old key survives the failure — nothing is lost, it is simply not cleaned up yet.
		_, kErr = walletKeyService.GetPrivateKey(ctx, oldAddress)
		require.NoError(t, kErr)

		horizonClientMock.AssertExpectations(t)
	})

	t.Run("--wallet-id finishes an earlier rotation whose merge already executed", func(t *testing.T) {
		wallet, oldAddress := seedWallet(t, "wallet-rotate-repair")
		// The earlier run stored this key and its merge confirmed, but the wallet row was never updated.
		merged := keypair.MustRandom()
		require.NoError(t, walletKeyService.StoreKey(ctx, merged.Address(), merged.Seed()))

		submitterEngine, horizonClientMock, _, distAccResolverMock := newSubmitterEngine(t)
		distAccServiceMock := mocks.NewMockDistributionAccountService(t)
		distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(tenantAccount, nil).Once()

		const mergeTx = "3615f844a26b885b4967f0ea227c9eebbe8ab5d0f1c0d64d973ed455816a30e1"
		mergeOp := operations.AccountMerge{Base: operations.Base{TransactionHash: mergeTx}, Account: oldAddress, Into: merged.Address()}
		history, txOps := operations.OperationsPage{}, operations.OperationsPage{}
		history.Embedded.Records = []operations.Operation{mergeOp}
		txOps.Embedded.Records = []operations.Operation{operations.CreateAccount{Funder: oldAddress, Account: merged.Address()}, mergeOp}
		horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{AccountID: oldAddress}).
			Return(horizon.Account{}, horizonclient.Error{Problem: problem.P{Type: "https://stellar.org/horizon-errors/not_found", Status: http.StatusNotFound}}).
			Once()
		horizonClientMock.On("Operations", horizonclient.OperationRequest{ForAccount: oldAddress, Order: horizonclient.OrderDesc, Limit: 200}).
			Return(history, nil).
			Once()
		horizonClientMock.On("Operations", horizonclient.OperationRequest{ForTransaction: mergeTx, Limit: 200}).
			Return(txOps, nil).
			Once()

		service := DistributionAccountService{
			distAccService:             distAccServiceMock,
			submitterEngine:            submitterEngine,
			tenantManager:              tenantManager,
			maxBaseFee:                 100,
			nativeAssetBootstrapAmount: 5,
			models:                     models,
			walletKeyService:           walletKeyService,
			walletID:                   wallet.ID,
		}
		require.NoError(t, service.rotateDistributionAccount(tenantCtx))

		// The row names the merged-into account and its key stays; nothing was migrated (no balance read or signing).
		rotated, gErr := models.DistributionWallets.Get(ctx, dbConnectionPool, wallet.ID)
		require.NoError(t, gErr)
		require.NotNil(t, rotated.Address)
		assert.Equal(t, merged.Address(), *rotated.Address)
		_, kErr := walletKeyService.GetPrivateKey(ctx, merged.Address())
		require.NoError(t, kErr)
		_, kErr = walletKeyService.GetPrivateKey(ctx, oldAddress)
		require.ErrorIs(t, kErr, tssStore.ErrRecordNotFound)

		horizonClientMock.AssertExpectations(t)
	})

	t.Run("--wallet-id deletes the new key when the tx was never sent", func(t *testing.T) {
		wallet, oldAddress := seedWallet(t, "wallet-rotate-unsent")
		oldAccount := schema.TransactionAccount{
			Address: oldAddress,
			Type:    wallet.AccountType,
			Status:  wallet.AccountStatus,
		}

		submitterEngine, horizonClientMock, signerRouterMock, distAccResolverMock := newSubmitterEngine(t)
		distAccServiceMock := mocks.NewMockDistributionAccountService(t)
		distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(tenantAccount, nil).Once()
		distAccServiceMock.
			On("GetBalances", mock.Anything, &oldAccount).
			Return(map[data.Asset]decimal.Decimal{{Code: "XLM"}: decimal.NewFromFloat(20.0)}, nil).
			Once()
		horizonClientMock.On("AccountDetail", horizonclient.AccountRequest{AccountID: oldAddress}).
			Return(horizon.Account{AccountID: oldAddress, Sequence: 100}, nil).
			Twice()
		var mintedAddress string
		signerRouterMock.
			On("SignStellarTransaction", mock.Anything, mock.AnythingOfType("*txnbuild.Transaction"), oldAccount, mock.AnythingOfType("schema.TransactionAccount")).
			Run(func(args mock.Arguments) {
				mintedAddress = args.Get(3).(schema.TransactionAccount).Address
			}).
			Return(nil, fmt.Errorf("signing error")).
			Once()

		service := DistributionAccountService{
			distAccService:             distAccServiceMock,
			submitterEngine:            submitterEngine,
			tenantManager:              tenantManager,
			maxBaseFee:                 100,
			nativeAssetBootstrapAmount: 5,
			models:                     models,
			walletKeyService:           walletKeyService,
			walletID:                   wallet.ID,
		}
		require.ErrorContains(t, service.rotateDistributionAccount(tenantCtx), "not executed, so nothing moved")
		require.NotEmpty(t, mintedAddress)

		// The new key is gone; the old key and the wallet row are untouched.
		_, kErr := walletKeyService.GetPrivateKey(ctx, mintedAddress)
		require.ErrorIs(t, kErr, tssStore.ErrRecordNotFound)
		_, kErr = walletKeyService.GetPrivateKey(ctx, oldAddress)
		require.NoError(t, kErr)
		unchanged, gErr := models.DistributionWallets.Get(ctx, dbConnectionPool, wallet.ID)
		require.NoError(t, gErr)
		require.NotNil(t, unchanged.Address)
		assert.Equal(t, oldAddress, *unchanged.Address)

		horizonClientMock.AssertExpectations(t)
	})

	t.Run("rejects wallets that cannot be rotated", func(t *testing.T) {
		pendingWallet, pErr := models.DistributionWallets.Insert(ctx, dbConnectionPool, data.DistributionWalletInsert{
			Name:        "wallet-rotate-pending",
			AccountType: schema.DistributionAccountStellarDBVault,
		})
		require.NoError(t, pErr)

		archivedWallet, aAddress := seedWallet(t, "wallet-rotate-archived")
		_, aErr := models.DistributionWallets.Archive(ctx, dbConnectionPool, archivedWallet.ID)
		require.NoError(t, aErr)

		circleWallet, cErr := models.DistributionWallets.Insert(ctx, dbConnectionPool, data.DistributionWalletInsert{
			Name:        "wallet-rotate-circle",
			AccountType: schema.DistributionAccountCircleDBVault,
		})
		require.NoError(t, cErr)
		circleWallet, cErr = models.DistributionWallets.UpdateAddress(ctx, dbConnectionPool, circleWallet.ID, keypair.MustRandom().Address())
		require.NoError(t, cErr)
		circleWallet, cErr = models.DistributionWallets.Activate(ctx, dbConnectionPool, circleWallet.ID)
		require.NoError(t, cErr)

		testCases := []struct {
			name          string
			walletID      string
			expectedError string
		}{
			{
				name:          "unknown wallet",
				walletID:      "11111111-1111-1111-1111-111111111111",
				expectedError: "getting distribution wallet",
			},
			{
				name:          "pending wallet",
				walletID:      pendingWallet.ID,
				expectedError: "only ACTIVE distribution wallets can be rotated",
			},
			{
				name:          "archived wallet",
				walletID:      archivedWallet.ID,
				expectedError: "only ACTIVE distribution wallets can be rotated",
			},
			{
				name:          "non-Stellar wallet",
				walletID:      circleWallet.ID,
				expectedError: "rotation is only supported for DISTRIBUTION_ACCOUNT.STELLAR.DB_VAULT wallets",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				submitterEngine, horizonClientMock, _, distAccResolverMock := newSubmitterEngine(t)
				distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(tenantAccount, nil).Once()

				service := DistributionAccountService{
					distAccService:             mocks.NewMockDistributionAccountService(t),
					submitterEngine:            submitterEngine,
					tenantManager:              tenantManager,
					maxBaseFee:                 100,
					nativeAssetBootstrapAmount: 5,
					models:                     models,
					walletKeyService:           walletKeyService,
					walletID:                   tc.walletID,
				}
				require.ErrorContains(t, service.rotateDistributionAccount(tenantCtx), tc.expectedError)
				horizonClientMock.AssertExpectations(t)
			})
		}

		// The archived wallet's key is untouched by the rejection.
		_, kErr := walletKeyService.GetPrivateKey(ctx, aAddress)
		require.NoError(t, kErr)
	})

	t.Run("--wallet-id naming the default wallet takes the tenant-account path", func(t *testing.T) {
		currentDefault, dErr := models.DistributionWallets.GetDefault(ctx, dbConnectionPool)
		require.NoError(t, dErr)
		require.NotNil(t, currentDefault.Address)
		currentAccount := schema.NewDefaultStellarTransactionAccount(*currentDefault.Address)

		submitterEngine, horizonClientMock, signerRouterMock, distAccResolverMock := newSubmitterEngine(t)
		distAccServiceMock := mocks.NewMockDistributionAccountService(t)

		rotatedAccount := schema.NewDefaultStellarTransactionAccount(keypair.MustRandom().Address())
		distAccResolverMock.On("DistributionAccountFromContext", mock.Anything).Return(currentAccount, nil).Once()
		signerRouterMock.
			On("BatchInsert", mock.Anything, schema.DistributionAccountStellarDBVault, 1).
			Return([]schema.TransactionAccount{rotatedAccount}, nil).
			Once()
		setupWalletMergeMocks(t, distAccServiceMock, horizonClientMock, signerRouterMock, currentAccount, new(string))
		signerRouterMock.On("Delete", mock.Anything, currentAccount).Return(nil).Once()

		service := DistributionAccountService{
			distAccService:             distAccServiceMock,
			submitterEngine:            submitterEngine,
			tenantManager:              tenantManager,
			maxBaseFee:                 100,
			nativeAssetBootstrapAmount: 5,
			models:                     models,
			walletKeyService:           walletKeyService,
			walletID:                   currentDefault.ID,
		}
		require.NoError(t, service.rotateDistributionAccount(tenantCtx))

		updatedTenant, tErr := tenantManager.GetTenantByID(ctx, testTenant.ID)
		require.NoError(t, tErr)
		assert.Equal(t, rotatedAccount.Address, *updatedTenant.DistributionAccountAddress)
		syncedDefault, sErr := models.DistributionWallets.GetDefault(ctx, dbConnectionPool)
		require.NoError(t, sErr)
		require.NotNil(t, syncedDefault.Address)
		assert.Equal(t, rotatedAccount.Address, *syncedDefault.Address)

		horizonClientMock.AssertExpectations(t)
	})
}
