import type { Tenant } from './tenantService';

/**
 * Extract required headers from tenant config
 * This is a pure function that doesn't depend on the tenantService instance
 * to avoid circular dependencies
 */
export function getTenantHeaders(tenant: Tenant | null): Record<string, string> {
  if (!tenant) {
    if (import.meta.env.DEV) {
      console.warn('getTenantHeaders: tenant is null');
    }
    // Do NOT return hardcoded credentials — fail closed
    throw new Error('Tenant configuration is required for authentication headers');
  }

  const headers: Record<string, string> = {};

  // x-tenant-id from tenant.tenant_id or tenant.id
  if (tenant.tenant_id) {
    headers['x-tenant-id'] = tenant.tenant_id;
  } else if ((tenant as any).id) {
    headers['x-tenant-id'] = String((tenant as any).id);
  } else {
    throw new Error('tenant_id is required');
  }

  // Keycloak headers must come from tenant feature_flags — no hardcoded fallbacks

  // Find auth feature flag for Keycloak headers
  const featureFlags = Array.isArray(tenant.feature_flags) ? tenant.feature_flags : [];

  if (import.meta.env.DEV) {
    console.log('getTenantHeaders: feature_flags', featureFlags);
    console.log('getTenantHeaders: tenant object', tenant);
  }

  const authFeature = featureFlags.find(
    (flag) => flag.name === 'auth'
  );

  if (import.meta.env.DEV) {
    console.log('getTenantHeaders: authFeature', authFeature);
  }

  if (authFeature?.config) {
    if (import.meta.env.DEV) {
      console.log('getTenantHeaders: authFeature.config', authFeature.config);
    }

    const realm = authFeature.config.realm;
    const pubKey = authFeature.config.public_rsa_key;
    const kcId = authFeature.config.id || authFeature.config.keycloak_id || authFeature.config.client_id;

    if (!realm || !pubKey || !kcId) {
      throw new Error('Incomplete auth feature flag config: realm, public_rsa_key, and id are required');
    }

    headers['x-keycloak-realm'] = String(realm);
    headers['x-keycloak-pub-key'] = String(pubKey);
    headers['x-keycloak-id'] = String(kcId);
  } else {
    throw new Error('Auth feature flag configuration is required');
  }

  // Find accounts feature flag
  const accountsFeature = featureFlags.find(
    (flag) => flag.name === 'accounts'
  );
  
  if (import.meta.env.DEV) {
    console.log('getTenantHeaders: accountsFeature', accountsFeature);
  }

  if (accountsFeature?.config?.account) {
    const account = accountsFeature.config.account as Record<string, unknown>;

    // x-ledger-id from feature_flags.accounts.config.account.ledger_id
    if (account.ledger_id) {
      headers['x-ledger-id'] = String(account.ledger_id);
    }

    // x-mint-id from feature_flags.accounts.config.account.id
    if (account.id) {
      headers['x-mint-id'] = String(account.id);
    }

    // x-mint-account-id from feature_flags.accounts.config.account.id
    if (account.id) {
      headers['x-mint-account-id'] = String(account.id);
    }
  }

  // x-staff-id = "staff"
  headers['x-staff-id'] = 'staff';

  return headers;
}

