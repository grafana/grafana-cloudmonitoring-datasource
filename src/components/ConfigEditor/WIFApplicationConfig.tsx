import { useState } from 'react';

import {
  type DataSourcePluginOptionsEditorProps,
  updateDatasourcePluginJsonDataOption,
  updateDatasourcePluginResetOption,
  updateDatasourcePluginSecureJsonDataOption,
} from '@grafana/data';
import { Alert, Field, Input, RadioButtonGroup, SecretInput, Stack } from '@grafana/ui';

import {
  type CloudMonitoringOptions,
  type CloudMonitoringSecureJsonData,
  type WIFIdentityMode,
} from '../../types/types';

type Props = DataSourcePluginOptionsEditorProps<CloudMonitoringOptions, CloudMonitoringSecureJsonData>;

const MODE_OPTIONS: Array<{ label: string; value: WIFIdentityMode; description: string }> = [
  {
    label: 'User',
    value: 'user',
    description: "Federates the signed-in user's token. Requires an active user session.",
  },
  {
    label: 'Application',
    value: 'application',
    description: 'Federates an application identity. Works for alerting, scheduled reports and public dashboards.',
  },
];

const parseScopes = (value: string): string[] => value.split(/[\s,]+/).filter(Boolean);

/**
 * Extra Workload Identity Federation settings, rendered below the SDK's WIF editor
 * (pool provider, service account email, default project). Lets the user choose
 * between federating the signed-in user and an application identity, and
 * configures the identity provider the plugin gets the application token from.
 */
export const WIFApplicationConfig = ({ options, onOptionsChange }: Props) => {
  const { jsonData, secureJsonFields } = options;
  const mode: WIFIdentityMode = jsonData.wifIdentityMode ?? 'user';
  const isApplication = mode === 'application';
  // Keep the raw text so typing separators isn't undone by re-rendering the parsed list.
  const [scopesText, setScopesText] = useState((jsonData.wifIdpScopes ?? []).join(' '));

  const onModeChange = (value: WIFIdentityMode) => {
    onOptionsChange({
      ...options,
      jsonData: {
        ...jsonData,
        wifIdentityMode: value,
        // The SDK sets oauthPassThru for every WIF data source. Only user mode forwards a token.
        oauthPassThru: value === 'user',
      },
    });
  };

  return (
    <Stack direction="column">
      <Field
        label="Identity mode"
        description="Which identity is federated to Google Cloud."
        data-testid="wif-identity-mode"
      >
        <RadioButtonGroup options={MODE_OPTIONS} value={mode} onChange={onModeChange} />
      </Field>
      {!isApplication && (
        <Alert title="Alerting is not supported in User mode" severity="info">
          The signed-in user&apos;s token is forwarded, so alert rules, scheduled reports and public dashboards
          can&apos;t use this data source. Choose Application to run without a user session.
        </Alert>
      )}
      {isApplication && (
        <>
          <Field
            label="Identity provider token URL"
            description="OAuth2 token endpoint of the identity provider (client credentials grant). Entra ID: https://login.microsoftonline.com/<tenant>/oauth2/v2.0/token. Okta: https://<org>.okta.com/oauth2/<authorization-server-id>/v1/token."
            required
          >
            <Input
              id="wifIdpTokenUrl"
              width={80}
              value={jsonData.wifIdpTokenUrl ?? ''}
              placeholder="https://login.microsoftonline.com/<tenant>/oauth2/v2.0/token"
              onChange={(e) =>
                updateDatasourcePluginJsonDataOption(
                  { options, onOptionsChange },
                  'wifIdpTokenUrl',
                  e.currentTarget.value
                )
              }
            />
          </Field>
          <Field
            label="Client ID"
            description="Client ID of the application (Entra ID service principal or Okta service app) whose identity is federated."
            required
          >
            <Input
              id="wifIdpClientId"
              width={80}
              value={jsonData.wifIdpClientId ?? ''}
              onChange={(e) =>
                updateDatasourcePluginJsonDataOption(
                  { options, onOptionsChange },
                  'wifIdpClientId',
                  e.currentTarget.value
                )
              }
            />
          </Field>
          <Field label="Client secret" required>
            <SecretInput
              id="wifIdpClientSecret"
              width={80}
              isConfigured={Boolean(secureJsonFields?.wifIdpClientSecret)}
              value={options.secureJsonData?.wifIdpClientSecret ?? ''}
              onReset={() => updateDatasourcePluginResetOption({ options, onOptionsChange }, 'wifIdpClientSecret')}
              onChange={(e) =>
                updateDatasourcePluginSecureJsonDataOption(
                  { options, onOptionsChange },
                  'wifIdpClientSecret',
                  e.currentTarget.value
                )
              }
            />
          </Field>
          <Field
            label="Scopes"
            required
            description="Space or comma separated. Entra ID: api://<app-id>/.default. Okta: a scope defined on the custom authorization server."
          >
            <Input
              id="wifIdpScopes"
              width={80}
              value={scopesText}
              placeholder="api://<app-id>/.default"
              onChange={(e) => {
                setScopesText(e.currentTarget.value);
                updateDatasourcePluginJsonDataOption(
                  { options, onOptionsChange },
                  'wifIdpScopes',
                  parseScopes(e.currentTarget.value)
                );
              }}
            />
          </Field>
        </>
      )}
    </Stack>
  );
};
