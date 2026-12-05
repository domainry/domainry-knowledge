package product

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/domainry/domainry-foundation/requestcontext"
	identitysdk "github.com/domainry/domainry-identity-sdk"
	identitymodule "github.com/domainry/domainry-identity/module"
)

func (host *Host) openIdentity(ctx context.Context, options Options) error {
	databasePath, err := filepath.Abs(options.DatabasePath)
	if err != nil {
		return err
	}
	factory := identitymodule.NewFactory(identityOptions(options.Identity))
	bootstrap, err := factory.OpenBootstrapWithDatabase(ctx, host.application.ApplicationKey, host.databaseHandle(databasePath))
	if err != nil {
		return fmt.Errorf("open Identity bootstrap module: %w", err)
	}
	if err = bootstrap.BindOperationsPersistence(); err != nil {
		_ = bootstrap.Close(context.Background())
		return fmt.Errorf("bind Identity bootstrap Operations persistence: %w", err)
	}
	catalog := identitysdk.ProjectRoleCatalog{
		SourceOwner:                       "module:knowledge",
		InitialTenantAdministratorRoleKey: knowledgeAdministratorRoleKey,
		Roles:                             knowledgeProjectRoleDefinitions(nil),
	}
	if err = bootstrap.BindBootstrapProjectRoleCatalog(ctx, catalog); err != nil {
		_ = bootstrap.Close(context.Background())
		return fmt.Errorf("bind Knowledge role catalog: %w", err)
	}
	request := identitysdk.TenantIdentityBootstrapRequest{
		ContractVersion: identitysdk.TenantIdentityBootstrapContractVersion,
		ContractHash:    identitysdk.TenantIdentityBootstrapContractHash,
		InvocationID:    "knowledge-product-bootstrap-v1", TenantID: host.tenantID,
		CompanyID: host.tenantID + "-company", CompanyCode: "KNOWLEDGE", CompanyName: "Knowledge Tenant",
		InitialAdminUserID: host.tenantID + "-admin", InitialAdminLoginID: strings.TrimSpace(options.AdminLogin), InitialAdminName: strings.TrimSpace(options.AdminName), InitialAdminPassword: options.AdminPassword,
	}
	tx, err := host.database.BeginTx(ctx, nil)
	if err != nil {
		_ = bootstrap.Close(context.Background())
		return err
	}
	receipt, bootstrapErr := bootstrap.BootstrapTenantIdentity(ctx, request, identitysdk.EmbeddedTransaction{Executor: tx})
	if bootstrapErr != nil {
		_ = tx.Rollback()
		_ = bootstrap.Close(context.Background())
		return fmt.Errorf("bootstrap Knowledge tenant identity: %w", bootstrapErr)
	}
	if err = tx.Commit(); err != nil {
		completionErr := bootstrap.CompleteTenantIdentityBootstrap(ctx, identitysdk.TenantIdentityBootstrapCompletion{TenantID: receipt.TenantID, ReceiptID: receipt.ReceiptID, Outcome: identitysdk.TenantIdentityBootstrapTransactionRolledBack})
		_ = bootstrap.Close(context.Background())
		return errors.Join(err, completionErr)
	}
	if !receipt.Replayed {
		if err = bootstrap.CompleteTenantIdentityBootstrap(ctx, identitysdk.TenantIdentityBootstrapCompletion{TenantID: receipt.TenantID, ReceiptID: receipt.ReceiptID, Outcome: identitysdk.TenantIdentityBootstrapTransactionCommitted}); err != nil {
			_ = bootstrap.Close(context.Background())
			return err
		}
	}
	if err = bootstrap.Close(ctx); err != nil {
		return err
	}

	host.identity, err = factory.OpenWithDatabase(ctx, host.application, host.databaseHandle(databasePath))
	if err != nil {
		return fmt.Errorf("open Identity module: %w", err)
	}
	if binder, ok := host.identity.(identitysdk.OperationsPersistenceBinding); !ok {
		return fmt.Errorf("Identity module Operations persistence binding is required")
	} else if err = binder.BindOperationsPersistence(); err != nil {
		return fmt.Errorf("bind Identity Operations persistence: %w", err)
	}
	if _, err = host.identity.Applications().Register(ctx, identitysdk.ApplicationRegistration{Application: host.application}); err != nil {
		return fmt.Errorf("register Knowledge application identity: %w", err)
	}
	return nil
}

func (host *Host) registerTrustedKnowledgeApplications(ctx context.Context) error {
	for _, registration := range host.trustedApplications.Registrations() {
		application := identitysdk.ApplicationRef{TenantID: identitysdk.TenantID(host.tenantID), ApplicationKey: identitysdk.ApplicationKey(registration.ApplicationKey)}
		if _, err := host.identity.Applications().Register(ctx, identitysdk.ApplicationRegistration{Application: application}); err != nil {
			return fmt.Errorf("register trusted Knowledge application %q: %w", registration.ApplicationKey, err)
		}
		resolution, err := host.identity.Principals().Resolve(requestcontext.WithTenantID(ctx, host.tenantID), identitysdk.PrincipalResolutionRequest{SubjectID: identitysdk.SubjectID(registration.ServiceUserID)})
		if err != nil || !resolution.Principal.Known || resolution.Principal.TenantID != host.tenantID || resolution.Principal.UserID != registration.ServiceUserID {
			return fmt.Errorf("trusted Knowledge application %q service user %q is unavailable", registration.ApplicationKey, registration.ServiceUserID)
		}
	}
	return nil
}
