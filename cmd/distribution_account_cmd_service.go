package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stellar/go-stellar-sdk/clients/horizonclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/protocols/horizon/operations"
	"github.com/stellar/go-stellar-sdk/support/log"
	"github.com/stellar/go-stellar-sdk/txnbuild"

	"github.com/stellar/stellar-disbursement-platform-backend/internal/data"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/sdpcontext"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/services"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/engine"
	tssSvc "github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/services"
	tssStore "github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/store"
	tssUtils "github.com/stellar/stellar-disbursement-platform-backend/internal/transactionsubmission/utils"
	"github.com/stellar/stellar-disbursement-platform-backend/pkg/schema"
	"github.com/stellar/stellar-disbursement-platform-backend/stellar-multitenant/pkg/tenant"
)

//go:generate mockery --name=DistAccCmdServiceInterface --case=underscore --structname=MockDistAccCmdServiceInterface --inpackage --filename=dist_acc_cmd_service_mock.go
type DistAccCmdServiceInterface interface {
	RotateDistributionAccount(ctx context.Context, distAccService DistributionAccountService) error
}

type DistAccCmdService struct{}

func (d *DistAccCmdService) RotateDistributionAccount(ctx context.Context, distAccService DistributionAccountService) error {
	return distAccService.rotateDistributionAccount(ctx)
}

var _ DistAccCmdServiceInterface = (*DistAccCmdService)(nil)

type DistributionAccountService struct {
	distAccService             services.DistributionAccountServiceInterface
	submitterEngine            engine.SubmitterEngine
	tenantManager              tenant.ManagerInterface
	maxBaseFee                 int64
	nativeAssetBootstrapAmount int

	// models is scoped to the TENANT schema, which owns distribution_wallets. Rotation must
	// leave that row pointing at the account it just created, so this is required for every
	// rotation — including the default one, whose wallet row used to be left stale.
	models *data.Models
	// walletKeyService owns per-wallet envelope-encrypted key material
	// (distribution_wallet_keys, per-wallet DEK wrapped by the host KEK). Required to rotate a
	// non-default wallet; the default wallet's key lives in the legacy vault instead.
	walletKeyService tssSvc.DistributionWalletKeyServiceInterface
	// vault holds the default account's keys; a re-run checks it before adopting an account
	// that an earlier run created.
	vault tssStore.DBVault
	// walletID selects which distribution wallet to rotate. Empty means the tenant's default
	// wallet, i.e. the tenant distribution account.
	walletID string
	// bridgeOnRamp redirects the tenant's Bridge virtual account when the default is rotated; nil when Bridge is off.
	bridgeOnRamp services.BridgeOnRamp
	// reconcileInterval and reconcileTimeout pace the inner-hash lookup after a submit returns no
	// verdict; zero means the defaults.
	reconcileInterval time.Duration
	reconcileTimeout  time.Duration
}

// rotateDistributionAccount rotates a distribution account by creating a new account from the old account,
// funding the new account, adding trustlines to the new account, transferring assets to the new account,
// removing trustlines from the old account and merging the old account into the new account.
//
// Without --wallet-id it rotates the tenant's default distribution account. With --wallet-id it
// rotates that wallet instead, minting the replacement keypair into distribution_wallet_keys
// under its own DEK.
//
// The row naming the live account is repointed before the old key is deleted. If a run stops after the merge
// executed, running the command again completes the rotation.
func (s *DistributionAccountService) rotateDistributionAccount(ctx context.Context) error {
	// Every rotation ends by repointing a distribution_wallets row, so fail before anything moves
	// on-chain if the tenant schema is not reachable.
	if s.models == nil {
		return fmt.Errorf("rotating distribution account: tenant schema models are not configured")
	}

	// 1. Get the current distribution account and check if it's a Stellar DB Vault account
	tenantAccount, err := s.submitterEngine.DistributionAccountFromContext(ctx)
	if err != nil {
		return fmt.Errorf("getting distribution account: %w", err)
	}
	if tenantAccount.Type != schema.DistributionAccountStellarDBVault {
		return fmt.Errorf("distribution account rotation is only supported for Stellar DB Vault accounts")
	}

	// 2. Resolve the wallet to rotate. The default wallet IS the tenant distribution account —
	// its key lives in the vault and the tenant row must move with it — so naming it explicitly
	// takes the same path as passing no --wallet-id at all.
	if s.walletID != "" {
		wallet, wErr := s.resolveWalletToRotate(ctx)
		if wErr != nil {
			return wErr
		}
		if !wallet.IsDefault {
			return s.rotateWalletAccount(ctx, wallet)
		}
	}

	return s.rotateDefaultAccount(ctx, tenantAccount)
}

// resolveWalletToRotate loads and validates the wallet named by --wallet-id. It mirrors the
// eligibility rules CreateWallet applies: only STELLAR.DB_VAULT wallets are handled in v1, and
// only a live (ACTIVE, provisioned) wallet can be rotated — a PENDING wallet has no account to
// merge, and an ARCHIVED one must not be brought back on-chain.
func (s *DistributionAccountService) resolveWalletToRotate(ctx context.Context) (*data.DistributionWallet, error) {
	wallet, err := s.models.DistributionWallets.Get(ctx, s.models.DBConnectionPool, s.walletID)
	if err != nil {
		return nil, fmt.Errorf("getting distribution wallet %q: %w", s.walletID, err)
	}
	if wallet.Status != data.ActiveDistributionWalletStatus {
		return nil, fmt.Errorf("distribution wallet %q is %s: only ACTIVE distribution wallets can be rotated", wallet.ID, wallet.Status)
	}
	if wallet.AccountType != schema.DistributionAccountStellarDBVault {
		return nil, fmt.Errorf("distribution wallet %q has account type %q: rotation is only supported for %s wallets", wallet.ID, wallet.AccountType, schema.DistributionAccountStellarDBVault)
	}
	if wallet.Address == nil || *wallet.Address == "" {
		return nil, fmt.Errorf("distribution wallet %q has no distribution account address to rotate", wallet.ID)
	}

	return wallet, nil
}

// rotateDefaultAccount rotates the tenant's default distribution account: a fresh keypair is
// minted into the vault, the old account is merged into it, and both rows that name the tenant's
// account — the tenant row (admin schema) and the default distribution_wallets row (tenant
// schema) — are repointed before the old key is deleted.
func (s *DistributionAccountService) rotateDefaultAccount(ctx context.Context, oldAccount schema.TransactionAccount) error {
	// 1. If an earlier run already merged the account, finish that rotation instead of starting a new one
	merged, found, err := s.findCompletedRotation(ctx, oldAccount, s.holdsVaultKey)
	if err != nil {
		return err
	}
	if found {
		return s.completeDefaultRotation(ctx, oldAccount, merged)
	}

	// 2. Create a new Stellar account from the old account
	newAccount, err := s.createNewStellarAccountFromAccount(ctx, oldAccount)
	if err != nil {
		return fmt.Errorf("creating new account: %w", err)
	}

	return s.completeDefaultRotation(ctx, oldAccount, *newAccount)
}

// completeDefaultRotation points both rows that name the tenant's account at newAccount, then deletes the
// old key. It runs only once the migration has executed.
func (s *DistributionAccountService) completeDefaultRotation(ctx context.Context, oldAccount, newAccount schema.TransactionAccount) error {
	// 1. Update the tenant with the new distribution account
	t, err := sdpcontext.GetTenantFromContext(ctx)
	if err != nil {
		return fmt.Errorf("couldn't get tenant from context: %w", err)
	}

	_, err = s.tenantManager.UpdateTenantConfig(ctx, &tenant.TenantUpdate{
		ID:                         t.ID,
		DistributionAccountAddress: newAccount.Address,
	})
	if err != nil {
		return fmt.Errorf("the funds are on %q, but updating the tenant's distribution account failed: %w. Run the command again to finish the rotation", newAccount.Address, err)
	}

	// 2. Point the default distribution wallet row at the new account too. If this fails, the tenant row
	// already names the live account, so a re-run rotates once more from it and syncs this row.
	if err = s.syncDefaultWalletRow(ctx, newAccount); err != nil {
		return fmt.Errorf("the funds are on %q and the tenant names it, but syncing the default distribution wallet failed: %w. Run the command again: it rotates once more from %q and syncs both rows", newAccount.Address, err, newAccount.Address)
	}

	// 3. Delete the old account
  var deleteErr error
	if err = s.submitterEngine.Delete(ctx, oldAccount); err != nil {
		deleteErr = fmt.Errorf("the rotation to %q completed, but deleting old account %q from the vault failed: %w. Do not run the command again: that account no longer exists, so its leftover key can be removed by hand", newAccount.Address, oldAccount.Address, err)
	}

	// 4. Point the Bridge virtual account at the new account.
	return errors.Join(deleteErr, s.redirectBridgeOnRamp(ctx, newAccount))
}

// syncDefaultWalletRow makes the tenant schema's default distribution wallet row mirror the
// rotated account (address, type and status).
func (s *DistributionAccountService) syncDefaultWalletRow(ctx context.Context, newAccount schema.TransactionAccount) error {
	address := newAccount.Address
	if _, err := s.models.DistributionWallets.EnsureDefaultWallet(ctx, s.models.DBConnectionPool, &address, newAccount.Type, newAccount.Status); err != nil {
		return fmt.Errorf("ensuring default distribution wallet points at %q: %w", address, err)
	}

	log.Ctx(ctx).Infof("🔗 Default distribution wallet now points at account %q", address)

	return nil
}

// bridgeRepairHint tells the operator how the tenant can point a stale Bridge virtual account at the default account.
const bridgeRepairHint = `Ask the tenant's Owner or Financial Controller to call PATCH /bridge-integration {"status":"READY_FOR_DEPOSIT"} to point it at the default account`

// redirectBridgeOnRamp points the tenant's Bridge virtual account, if it has one, at the rotated account.
func (s *DistributionAccountService) redirectBridgeOnRamp(ctx context.Context, newAccount schema.TransactionAccount) error {
	integration, err := s.models.BridgeIntegration.Get(ctx)
	if err != nil {
		if errors.Is(err, data.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("rotation completed, but checking for a Bridge virtual account failed: %w. %s", err, bridgeRepairHint)
	}
	if integration.CustomerID == nil || integration.VirtualAccountID == nil {
		return nil
	}
	if s.bridgeOnRamp == nil {
		return fmt.Errorf("rotation completed, but the Bridge on-ramp was not redirected because Bridge isn't configured for this command. %s", bridgeRepairHint)
	}
	if err = s.bridgeOnRamp.RedirectVirtualAccount(ctx, *integration.CustomerID, *integration.VirtualAccountID, newAccount); err != nil {
		log.Ctx(ctx).Errorf("Redirecting the Bridge virtual account after rotation failed: %v", err)
		return fmt.Errorf("rotation completed, but the Bridge on-ramp could not be redirected to the new account (see the log). %s", bridgeRepairHint)
	}
	return nil
}

// rotateWalletAccount rotates ONE non-default distribution wallet: it mints a fresh keypair into
// distribution_wallet_keys under its own DEK (exactly as
// DistributionWalletManagementService.CreateWallet does), merges the wallet's current account
// into it, repoints the wallet row, and only then deletes the superseded key. Sibling wallets and
// the tenant's distribution-account fields are never touched.
func (s *DistributionAccountService) rotateWalletAccount(ctx context.Context, wallet *data.DistributionWallet) error {
	if s.walletKeyService == nil {
		return fmt.Errorf("rotating distribution wallet %q: wallet key service is not configured", wallet.ID)
	}

	oldAccount := schema.TransactionAccount{
		Address: *wallet.Address,
		Type:    wallet.AccountType,
		Status:  wallet.AccountStatus,
	}

	// 1. If an earlier run already merged the account, finish that rotation instead of starting a new one.
	merged, found, err := s.findCompletedRotation(ctx, oldAccount, s.holdsWalletKey)
	if err != nil {
		return err
	}
	if found {
		return s.completeWalletRotation(ctx, wallet.ID, oldAccount, merged)
	}

	// 2. Read the current balances, then mint the replacement keypair with its own DEK. Reading
	// first means a failed read leaves no key behind.
	oldAccBalances, err := s.distAccService.GetBalances(ctx, &oldAccount)
	if err != nil {
		return fmt.Errorf("creating new account: getting old account balances: %w", err)
	}
	log.Ctx(ctx).Infof("🔨 Creating new distribution account for wallet %q from account %q", wallet.ID, oldAccount.Address)
	kp, err := keypair.Random()
	if err != nil {
		return fmt.Errorf("creating new account: generating keypair for distribution wallet %q: %w", wallet.ID, err)
	}
	if err = s.walletKeyService.StoreKey(ctx, kp.Address(), kp.Seed()); err != nil {
		return fmt.Errorf("creating new account: storing key for distribution wallet %q: %w", wallet.ID, err)
	}
	newAccount := schema.TransactionAccount{
		Address: kp.Address(),
		Type:    wallet.AccountType,
		Status:  wallet.AccountStatus,
	}

	// 3. Merge the wallet's current account into the new one.
	if err = s.migrateAccount(ctx, oldAccount, newAccount, oldAccBalances); err != nil {
		// Delete the new key only if the transaction cannot have created the new account; otherwise the funds may be on it.
		if errors.Is(err, errMigrationNotExecuted) || errors.Is(err, errMigrationFailed) {
			if delErr := s.walletKeyService.DeleteKey(ctx, newAccount.Address); delErr != nil {
				log.Ctx(ctx).Errorf("Deleting the unused key of new account %q: %v", newAccount.Address, delErr)
			}
		} else {
			log.Ctx(ctx).Warnf("Keeping the key of new account %q for distribution wallet %q: the migration transaction was sent", newAccount.Address, wallet.ID)
		}
		return fmt.Errorf("creating new account: %w", err)
	}

	return s.completeWalletRotation(ctx, wallet.ID, oldAccount, newAccount)
}

// completeWalletRotation points the wallet row at newAccount, then deletes the old key. It runs only once the
// migration has executed.
func (s *DistributionAccountService) completeWalletRotation(ctx context.Context, walletID string, oldAccount, newAccount schema.TransactionAccount) error {
	// 1. Point the wallet row at the new account BEFORE the old key is deleted, so a failure at
	// step 2 leaves the row naming an account we can still sign for. The write is idempotent.
	if _, err := s.models.DistributionWallets.SetRotatedAddress(ctx, s.models.DBConnectionPool, walletID, newAccount.Address); err != nil {
		return fmt.Errorf("the funds are on %q, but pointing distribution wallet %q at it failed: %w. Run the command again to finish the rotation", newAccount.Address, walletID, err)
	}

	// 2. Delete the old account's key.
	if err := s.walletKeyService.DeleteKey(ctx, oldAccount.Address); err != nil {
		return fmt.Errorf("the rotation of distribution wallet %q to %q completed, but deleting old account %q from distribution_wallet_keys failed: %w. Do not run the command again: that account no longer exists, so its leftover key can be removed by hand", walletID, newAccount.Address, oldAccount.Address, err)
	}

	return nil
}

// findCompletedRotation looks for an earlier run that merged the recorded account but never updated the records,
// and returns the account the funds went to. found is false if the recorded account still exists.
func (s *DistributionAccountService) findCompletedRotation(ctx context.Context, recorded schema.TransactionAccount, holdsKey func(context.Context, string) error) (schema.TransactionAccount, bool, error) {
	horizonClient := s.submitterEngine.HorizonClient

	_, err := horizonClient.AccountDetail(horizonclient.AccountRequest{AccountID: recorded.Address})
	if err == nil {
		return schema.TransactionAccount{}, false, nil
	}
	if !horizonclient.IsNotFoundError(err) {
		return schema.TransactionAccount{}, false, fmt.Errorf("looking up account %q, nothing was changed: %w", recorded.Address, err)
	}

	// 1. The merge out of the recorded account names the destination and the transaction.
	into, txHash, err := findAccountMerge(horizonClient, recorded.Address)
	if err != nil {
		return schema.TransactionAccount{}, false, err
	}
	if into == "" {
		return schema.TransactionAccount{}, false, fmt.Errorf("account %q was not found and Horizon has no record of it being merged, so nothing was changed: check the account on a block explorer, it may never have been funded or this Horizon may not have its history", recorded.Address)
	}

	// 2. The same transaction must have created the destination, as a rotation does. This rules out
	// adopting an account that already existed, such as another tenant's.
	txOps, err := horizonClient.Operations(horizonclient.OperationRequest{ForTransaction: txHash, Limit: 200})
	if err != nil {
		return schema.TransactionAccount{}, false, fmt.Errorf("reading the operations of transaction %s, nothing was changed: %w", txHash, err)
	}
	created := false
	for _, record := range txOps.Embedded.Records {
		if op, ok := record.(operations.CreateAccount); ok && op.Funder == recorded.Address && op.Account == into {
			created = true
			break
		}
	}
	if !created {
		return schema.TransactionAccount{}, false, fmt.Errorf("account %q was merged into %q by transaction %s, which did not create %q, so nothing was changed: it was not a rotation by this command", recorded.Address, into, txHash, into)
	}

	// 3. This SDP must hold the destination's key.
	if err = holdsKey(ctx, into); err != nil {
		return schema.TransactionAccount{}, false, fmt.Errorf("account %q was merged into %q by transaction %s, but the key of %q could not be loaded, so nothing was changed: if this SDP never held it, the old account's key may have been used by someone else: %w", recorded.Address, into, txHash, into, err)
	}

	log.Ctx(ctx).Infof("🔁 Account %q was already merged into %q by transaction %s; completing that rotation", recorded.Address, into, txHash)
	return schema.TransactionAccount{Address: into, Type: recorded.Type, Status: recorded.Status}, true, nil
}

const (
	historyPageLimit = 200
	maxHistoryPages  = 50
)

// findAccountMerge reads the account's operations newest first and returns the most recent merge out of it.
// Empty results mean Horizon has no such merge.
func findAccountMerge(horizonClient horizonclient.ClientInterface, address string) (into, txHash string, err error) {
	req := horizonclient.OperationRequest{ForAccount: address, Order: horizonclient.OrderDesc, Limit: historyPageLimit}
	for range maxHistoryPages {
		page, pageErr := horizonClient.Operations(req)
		if horizonclient.IsNotFoundError(pageErr) {
			return "", "", nil
		}
		if pageErr != nil {
			return "", "", fmt.Errorf("reading the history of account %q, nothing was changed: %w", address, pageErr)
		}
		records := page.Embedded.Records
		for _, record := range records {
			if op, ok := record.(operations.AccountMerge); ok && op.Account == address {
				return op.Into, op.TransactionHash, nil
			}
		}
		if len(records) < historyPageLimit {
			return "", "", nil
		}
		req.Cursor = records[len(records)-1].PagingToken()
	}
	return "", "", fmt.Errorf("account %q was not found and its latest %d operations on Horizon include no merge out of it, so nothing was changed: check the account on a block explorer", address, historyPageLimit*maxHistoryPages)
}

func (s *DistributionAccountService) holdsVaultKey(ctx context.Context, address string) error {
	if s.vault == nil {
		return errors.New("the vault is not configured")
	}
	if _, err := s.vault.Get(ctx, address); err != nil {
		return fmt.Errorf("getting the vault key: %w", err)
	}
	return nil
}

func (s *DistributionAccountService) holdsWalletKey(ctx context.Context, address string) error {
	if _, err := s.walletKeyService.GetPrivateKey(ctx, address); err != nil {
		return fmt.Errorf("getting the wallet key: %w", err)
	}
	return nil
}

func (s *DistributionAccountService) createNewStellarAccountFromAccount(ctx context.Context, oldAccount schema.TransactionAccount) (*schema.TransactionAccount, error) {
	// 1. Read the old account's balances, then create the new account and persist its key. Reading
	// first means a failed read leaves no key behind.
	oldAccBalances, err := s.distAccService.GetBalances(ctx, &oldAccount)
	if err != nil {
		return nil, fmt.Errorf("getting old account balances: %w", err)
	}
	log.Ctx(ctx).Infof("🔨 Creating new distribution account from account %q", oldAccount.Address)
	newAccounts, err := s.submitterEngine.BatchInsert(ctx, schema.DistributionAccountStellarDBVault, 1)
	if err != nil {
		return nil, fmt.Errorf("inserting new account: %w", err)
	}
	if len(newAccounts) != 1 {
		return nil, fmt.Errorf("expected 1 new account, got %d", len(newAccounts))
	}
	newAccount := newAccounts[0]

	if err = s.migrateAccount(ctx, oldAccount, newAccount, oldAccBalances); err != nil {
		// Delete the new key only if the transaction cannot have created the new account; otherwise the funds may be on it.
		if errors.Is(err, errMigrationNotExecuted) || errors.Is(err, errMigrationFailed) {
			if delErr := s.submitterEngine.Delete(ctx, newAccount); delErr != nil {
				log.Ctx(ctx).Errorf("Deleting the unused key of new account %q: %v", newAccount.Address, delErr)
			}
		} else {
			log.Ctx(ctx).Warnf("Keeping the key of new account %q: the migration transaction was sent", newAccount.Address)
		}
		return nil, err
	}

	return &newAccount, nil
}

// migrateAccount funds newAccount out of oldAccount, recreates oldAccount's trustlines and
// balances on it, and merges oldAccount into it — all in a single Stellar transaction. It is
// agnostic about where either account's key material is stored.
func (s *DistributionAccountService) migrateAccount(ctx context.Context, oldAccount, newAccount schema.TransactionAccount, oldAccBalances map[data.Asset]decimal.Decimal) error {
	// 1. Build operations to create new account and merge old account
	var operations []txnbuild.Operation
	numberOfTrustlines := len(oldAccBalances) - 1 // Subtract 1 for the native asset
	operations = append(operations, s.buildCreateAccountOperation(ctx, newAccount, numberOfTrustlines))
	operations = append(operations, s.buildMergeAccountsOperations(ctx, newAccount, oldAccount, oldAccBalances)...)

	// 2. Build and sign the transaction. Nothing has been sent if this fails.
	feeBumpTx, maxLedger, err := s.buildMigrationTx(ctx, oldAccount, newAccount, operations)
	if err != nil {
		return fmt.Errorf("%w: building and signing transaction: %w", errMigrationNotExecuted, err)
	}

	// 3. Submit it and confirm on the ledger whether it executed.
	if err = s.submitMigrationTx(ctx, feeBumpTx, maxLedger, oldAccount, newAccount); err != nil {
		return fmt.Errorf("submitting account migration transaction: %w", err)
	}

	return nil
}

func (s *DistributionAccountService) buildCreateAccountOperation(ctx context.Context, newAccount schema.TransactionAccount, numberOfTrustlines int) txnbuild.Operation {
	baseReserveFee := decimal.NewFromFloat(0.5)
	baseReserves := decimal.NewFromInt(2).Mul(baseReserveFee)                              // 2 base reserves to exist on the ledger
	trustlineReserves := decimal.NewFromInt(int64(numberOfTrustlines)).Mul(baseReserveFee) // 1 base reserve per trustline
	minimumFundingAmount := baseReserves.Add(trustlineReserves)
	bootstrapAmount := decimal.NewFromInt(int64(s.nativeAssetBootstrapAmount))
	fundingAmount := decimal.Max(bootstrapAmount, minimumFundingAmount)

	log.Ctx(ctx).Infof("💰 Funding new account %q with %s XLMs", newAccount.Address, fundingAmount.StringFixed(2))

	return &txnbuild.CreateAccount{
		Destination: newAccount.Address,
		Amount:      fundingAmount.String(),
	}
}

func (s *DistributionAccountService) buildMergeAccountsOperations(ctx context.Context,
	newAccount, oldAccount schema.TransactionAccount,
	oldAccBalances map[data.Asset]decimal.Decimal,
) []txnbuild.Operation {
	var mergeOps []txnbuild.Operation

	for asset, balance := range oldAccBalances {
		if asset.IsNative() {
			continue
		}

		log.Ctx(ctx).Infof("🤝 Adding trustline for asset [%s:%s] to account %q", asset.Code, asset.Issuer, newAccount.Address)
		mergeOps = append(mergeOps,
			&txnbuild.ChangeTrust{
				Line: txnbuild.ChangeTrustAssetWrapper{
					Asset: asset.ToBasicAsset(),
				},
				Limit:         "", // Empty means no limit.
				SourceAccount: newAccount.Address,
			})

		if !balance.IsZero() {
			log.Ctx(ctx).Infof("💸 Transferring %s %s to account %q", balance.StringFixed(2), asset.Code, newAccount.Address)
			mergeOps = append(mergeOps, &txnbuild.Payment{
				Destination: newAccount.Address,
				Asset:       asset.ToBasicAsset(),
				Amount:      balance.String(),
			})
		}

		log.Ctx(ctx).Infof("🗑️ Removing trustline for asset [%s:%s] from account %q", asset.Code, asset.Issuer, oldAccount.Address)
		mergeOps = append(mergeOps,
			&txnbuild.ChangeTrust{
				Line: txnbuild.ChangeTrustAssetWrapper{
					Asset: asset.ToBasicAsset(),
				},
				Limit: "0", // Remove trustline by setting limit to 0
			})
	}

	// Add account merge as the final operation
	mergeOps = append(mergeOps, &txnbuild.AccountMerge{
		Destination: newAccount.Address,
	})

	return mergeOps
}

// buildMigrationTx builds and signs the fee-bumped migration transaction and returns its last valid ledger.
func (s *DistributionAccountService) buildMigrationTx(ctx context.Context, oldAccount, newAccount schema.TransactionAccount, ops []txnbuild.Operation) (*txnbuild.FeeBumpTransaction, uint32, error) {
	horizonClient := s.submitterEngine.HorizonClient
	hostAccount := s.submitterEngine.HostDistributionAccount()

	// 1. Refresh old account details for the latest sequence number
	oldAccountDetails, err := horizonClient.AccountDetail(horizonclient.AccountRequest{
		AccountID: oldAccount.Address,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("refreshing old account details: %w", err)
	}

	// 2. Build transaction from operations
	ledgerBounds, err := s.submitterEngine.LedgerNumberTracker.GetLedgerBounds()
	if err != nil {
		return nil, 0, fmt.Errorf("getting ledger bounds: %w", err)
	}
	preconditions := txnbuild.Preconditions{
		LedgerBounds: ledgerBounds,
		TimeBounds:   txnbuild.NewTimeout(15),
	}
	transferTx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        &oldAccountDetails,
			IncrementSequenceNum: true,
			Operations:           ops,
			BaseFee:              s.maxBaseFee,
			Preconditions:        preconditions,
		},
	)
	if err != nil {
		return nil, 0, fmt.Errorf("creating transaction for operations %w", err)
	}

	// 3. Sign Tx with the old and new accounts
	transferTx, err = s.submitterEngine.SignStellarTransaction(ctx, transferTx, oldAccount, newAccount)
	if err != nil {
		return nil, 0, fmt.Errorf("signing transfer transaction: %w", err)
	}

	// 4. Create fee bump transaction
	feeBumpTx, err := txnbuild.NewFeeBumpTransaction(
		txnbuild.FeeBumpTransactionParams{
			Inner:      transferTx,
			FeeAccount: hostAccount.Address,
			BaseFee:    s.maxBaseFee,
		},
	)
	if err != nil {
		return nil, 0, fmt.Errorf("creating fee bump transaction: %w", err)
	}

	// 5. Sign the fee bump with host account
	feeBumpTx, err = s.submitterEngine.SignFeeBumpStellarTransaction(ctx, feeBumpTx, hostAccount)
	if err != nil {
		return nil, 0, fmt.Errorf("signing fee bump transaction with host account %s: %w", hostAccount, err)
	}

	return feeBumpTx, ledgerBounds.MaxLedger, nil
}

// errMigrationNotExecuted marks a migration transaction that was never sent, or was refused or failed.
var errMigrationNotExecuted = errors.New("not executed, so nothing moved")

// errMigrationFailed marks a migration transaction the ledger shows as included but failed.
var errMigrationFailed = errors.New("included but failed, so nothing moved")

const (
	defaultReconcileInterval = 6 * time.Second
	defaultReconcileTimeout  = 2 * time.Minute
)

// submitMigrationTx returns nil once the migration executed. Its error wraps errMigrationNotExecuted or
// errMigrationFailed only when the transaction cannot have created the new account.
func (s *DistributionAccountService) submitMigrationTx(ctx context.Context, feeBumpTx *txnbuild.FeeBumpTransaction, maxLedger uint32, oldAccount, newAccount schema.TransactionAccount) error {
	innerHash, err := feeBumpTx.InnerTransaction().HashHex(s.submitterEngine.SignerRouter.NetworkPassphrase())
	if err != nil {
		return fmt.Errorf("%w: hashing the transaction: %w", errMigrationNotExecuted, err)
	}

	_, err = s.submitterEngine.HorizonClient.SubmitFeeBumpTransactionWithOptions(
		feeBumpTx,
		horizonclient.SubmitTxOpts{SkipMemoRequiredCheck: true},
	)
	if err != nil {
		hErr := tssUtils.NewHorizonErrorWrapper(err)
		if !hErr.IsOutcomeUnknown() {
			return fmt.Errorf("%w: %w", errMigrationNotExecuted, hErr)
		}
		// A fee bump can be replaced (CAP-15), so only the inner transaction shows whether the merge executed.
		log.Ctx(ctx).Warnf("No verdict on account migration transaction %s (%v); checking the ledger", innerHash, hErr)
		if err = s.reconcileMigrationTx(ctx, innerHash, maxLedger, oldAccount, newAccount); err != nil {
			return err
		}
	}

	log.Ctx(ctx).Infof("🎉 Successfully rotated from account %q to account %q", oldAccount.Address, newAccount.Address)

	return nil
}

// reconcileMigrationTx looks the inner transaction up until it is found or Horizon has ingested its last valid
// ledger. It returns nil only if the transaction executed.
func (s *DistributionAccountService) reconcileMigrationTx(ctx context.Context, innerHash string, maxLedger uint32, oldAccount, newAccount schema.TransactionAccount) error {
	interval, timeout := s.reconcileInterval, s.reconcileTimeout
	if interval == 0 {
		interval = defaultReconcileInterval
	}
	if timeout == 0 {
		timeout = defaultReconcileTimeout
	}
	deadline := time.Now().Add(timeout)
	outcomeUnknown := func(cause error) error {
		return fmt.Errorf("could not confirm transaction %s (%w), which may have merged %q into %q. "+
			"Wait a minute, then run the command again: it completes the rotation if the merge executed, or starts a new one if it did not",
			innerHash, cause, oldAccount.Address, newAccount.Address)
	}

	for {
		// Read the ledger first: a 404 is final only if the lookup ran after the last valid ledger was ingested.
		ledger, ledgerErr := s.submitterEngine.LedgerNumberTracker.GetLedgerNumber()
		boundPassed := ledgerErr == nil && ledger >= int(maxLedger)

		tx, err := s.submitterEngine.HorizonClient.TransactionDetail(innerHash)
		switch {
		case err == nil && tx.Successful:
			if host := s.submitterEngine.HostDistributionAccount().Address; tx.FeeAccount != host {
				log.Ctx(ctx).Warnf("Account migration transaction %s executed under a fee bump paid by %s, not the host: the SDP's fee bump was replaced", innerHash, tx.FeeAccount)
			}
			return nil
		case err == nil:
			return fmt.Errorf("transaction %s was %w: see its result on a block explorer, and run the command again once the cause is fixed", innerHash, errMigrationFailed)
		case horizonclient.IsNotFoundError(err) && boundPassed:
			return fmt.Errorf("transaction %s was not included by its last valid ledger %d, so nothing moved: run the command again", innerHash, maxLedger)
		case !horizonclient.IsNotFoundError(err):
			log.Ctx(ctx).Warnf("Looking up account migration transaction %s: %v", innerHash, err)
		}

		if time.Now().After(deadline) {
			return outcomeUnknown(fmt.Errorf("no answer after %s", timeout))
		}
		select {
		case <-ctx.Done():
			return outcomeUnknown(ctx.Err())
		case <-time.After(interval):
		}
	}
}
