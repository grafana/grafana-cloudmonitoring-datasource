import { config } from '@grafana/runtime';

/**
 * Checks whether the current Grafana instance is running on Grafana Cloud.
 *
 * Cloud instances use a namespace of the form `stacks-{stackId}`, whereas
 * on-prem instances use an org-based namespace (for example `org-{orgId}`).
 *
 * Workload Identity Federation relies on Grafana Cloud's auth middleware to
 * exchange the external identity for a Google Cloud access token, so the option
 * is only offered on Cloud.
 *
 * @returns true if the instance is Grafana Cloud, false otherwise
 */
export function isCloud(): boolean {
  return config.namespace?.startsWith('stacks-') ?? false;
}

/** Auth type the backend uses internally for Workload Identity Federation with an application identity. */
export const WIF_APPLICATION_AUTH_TYPE = 'workloadIdentityFederationApp';

/**
 * Whether the settings select Workload Identity Federation with an application
 * identity (client credentials) rather than the signed-in user. Mirrors the
 * backend's resolveAuthenticationType, including the
 * 'workloadIdentityFederationApp' authenticationType alias.
 */
export function isWIFApplicationIdentity(jsonData: { authenticationType?: string; wifIdentityMode?: string }): boolean {
  return (
    jsonData.authenticationType === WIF_APPLICATION_AUTH_TYPE ||
    (jsonData.authenticationType === 'workloadIdentityFederation' && jsonData.wifIdentityMode === 'application')
  );
}
