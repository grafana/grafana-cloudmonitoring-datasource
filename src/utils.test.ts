import { isWIFApplicationIdentity } from './utils';

describe('isWIFApplicationIdentity', () => {
  it.each([
    [{ authenticationType: 'workloadIdentityFederation', wifIdentityMode: 'application' }, true],
    [{ authenticationType: 'workloadIdentityFederationApp' }, true],
    [{ authenticationType: 'workloadIdentityFederation' }, false],
    [{ authenticationType: 'workloadIdentityFederation', wifIdentityMode: 'user' }, false],
    // the mode only applies to Workload Identity Federation
    [{ authenticationType: 'jwt', wifIdentityMode: 'application' }, false],
    [{}, false],
  ])('%j -> %s', (jsonData, expected) => {
    expect(isWIFApplicationIdentity(jsonData)).toBe(expected);
  });
});
