import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';

import { type DataSourceSettings } from '@grafana/data';

import { type CloudMonitoringOptions, type CloudMonitoringSecureJsonData } from '../../types/types';

import { WIFApplicationConfig } from './WIFApplicationConfig';

type Settings = DataSourceSettings<CloudMonitoringOptions, CloudMonitoringSecureJsonData>;

const makeOptions = (
  jsonData: Partial<CloudMonitoringOptions> = {},
  secureJsonFields: Settings['secureJsonFields'] = {}
) =>
  ({
    jsonData: { authenticationType: 'workloadIdentityFederation', oauthPassThru: true, ...jsonData },
    secureJsonFields,
    secureJsonData: {},
  }) as unknown as Settings;

describe('WIFApplicationConfig', () => {
  it('defaults to user mode, warns about alerting and hides the identity provider fields', () => {
    render(<WIFApplicationConfig options={makeOptions()} onOptionsChange={jest.fn()} />);
    expect(screen.getByText('Alerting is not supported in User mode')).toBeInTheDocument();
    expect(screen.queryByLabelText(/Identity provider token URL/)).not.toBeInTheDocument();
  });

  it('shows the identity provider fields in application mode', () => {
    render(
      <WIFApplicationConfig options={makeOptions({ wifIdentityMode: 'application' })} onOptionsChange={jest.fn()} />
    );
    expect(screen.queryByText('Alerting is not supported in User mode')).not.toBeInTheDocument();
    expect(screen.getByLabelText(/Identity provider token URL/)).toBeInTheDocument();
    expect(screen.getByLabelText(/Client ID/)).toBeInTheDocument();
    expect(screen.getByLabelText(/Client secret/)).toBeInTheDocument();
    expect(screen.getByLabelText(/Scopes/)).toBeInTheDocument();
  });

  it('turns off oauthPassThru when switching to application mode, and back on for user mode', async () => {
    const onOptionsChange = jest.fn();
    const { rerender } = render(<WIFApplicationConfig options={makeOptions()} onOptionsChange={onOptionsChange} />);

    await userEvent.click(screen.getByLabelText('Application'));
    expect(onOptionsChange).toHaveBeenLastCalledWith(
      expect.objectContaining({
        jsonData: expect.objectContaining({ wifIdentityMode: 'application', oauthPassThru: false }),
      })
    );

    rerender(
      <WIFApplicationConfig
        options={makeOptions({ wifIdentityMode: 'application', oauthPassThru: false })}
        onOptionsChange={onOptionsChange}
      />
    );
    await userEvent.click(screen.getByLabelText('User'));
    expect(onOptionsChange).toHaveBeenLastCalledWith(
      expect.objectContaining({ jsonData: expect.objectContaining({ wifIdentityMode: 'user', oauthPassThru: true }) })
    );
  });

  it('stores scopes as a list', async () => {
    const onOptionsChange = jest.fn();
    render(
      <WIFApplicationConfig
        options={makeOptions({ wifIdentityMode: 'application' })}
        onOptionsChange={onOptionsChange}
      />
    );
    await userEvent.type(screen.getByLabelText(/Scopes/), 'a b,c');
    expect(onOptionsChange).toHaveBeenLastCalledWith(
      expect.objectContaining({ jsonData: expect.objectContaining({ wifIdpScopes: ['a', 'b', 'c'] }) })
    );
  });

  it('shows the client secret as configured and offers a reset', () => {
    render(
      <WIFApplicationConfig
        options={makeOptions({ wifIdentityMode: 'application' }, { wifIdpClientSecret: true })}
        onOptionsChange={jest.fn()}
      />
    );
    expect(screen.getByRole('button', { name: /reset/i })).toBeInTheDocument();
  });
});
