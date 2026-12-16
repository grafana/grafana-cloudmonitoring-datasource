# Workload Identity Federation (WIF) developer guide

This guide is for engineers who work on Workload Identity Federation in the Google Cloud Monitoring data source. It explains how WIF works and how to set up a test environment: Microsoft Entra ID, Google Cloud and Grafana.

All values are placeholders such as `<TENANT_ID>`. Use your own test resources, and never commit real tenant IDs, client IDs, object IDs, project numbers or secrets to this repository.

- [1. What is WIF](#1-what-is-wif)
- [2. Create a WIF pool and provider in GCP](#2-create-a-wif-pool-and-provider-in-gcp)
- [3. WIF - user mode](#3-wif---user-mode)
- [4. WIF - application mode](#4-wif---application-mode)
- [5. Test locally](#5-test-locally)
- [6. Grafana Cloud](#6-grafana-cloud)
- [7. Troubleshooting](#7-troubleshooting)
- [8. Clean up](#8-clean-up)

## 1. What is WIF

[Workload Identity Federation](https://cloud.google.com/iam/docs/workload-identity-federation) lets an identity from another identity provider (IdP), such as Entra ID or Okta, access Google Cloud without a service account key. The data source sends a token issued by the IdP to Google's Security Token Service (STS). STS checks the token against a workload identity pool provider and returns a short-lived Google access token.

Users prefer it to the JWT key file because no long-lived Google credential is stored in Grafana.

### Terms

| Term                          | Meaning                                                                                                                                                                                                                                                                                                                           |
| ----------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Workload identity pool        | A container for external identities in a Google Cloud project. It is the trust boundary: principals are named relative to a pool.                                                                                                                                                                                                 |
| Pool provider                 | The trust configuration for one IdP: the issuer URL, the allowed audiences, an attribute mapping and an optional attribute condition.                                                                                                                                                                                             |
| Attribute mapping             | Maps token claims to Google attributes. `google.subject` is required; `google.groups` is optional.                                                                                                                                                                                                                                |
| Attribute condition           | A CEL expression evaluated on the token claims. STS refuses tokens that don't match it.                                                                                                                                                                                                                                           |
| Principal                     | A federated identity, used in IAM bindings. One subject: `principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/subject/<SUBJECT>`. A group: `principalSet://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/group/<GROUP_ID>`. |
| STS                           | `sts.googleapis.com`. Exchanges the IdP token for a federated Google access token.                                                                                                                                                                                                                                                |
| Service account impersonation | Optional. The federated token calls `iamcredentials.googleapis.com` to get a token for a service account. The principal needs `roles/iam.workloadIdentityUser` on that service account. Without impersonation, IAM roles are granted directly to the principal.                                                                   |

### Two identity modes

The data source's **Identity mode** setting picks which identity is federated.

|                                                | User mode                                                                            | Application mode                                                                 |
| ---------------------------------------------- | ------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------- |
| Identity federated                             | The signed-in Grafana user                                                           | An IdP application (an Entra ID service principal or an Okta service app)        |
| IdP token                                      | The user's ID token from their OIDC sign-in to Grafana                               | Fetched by the plugin with the OAuth2 client credentials grant                   |
| STS exchange done by                           | Grafana Cloud, before the request reaches the plugin                                 | The plugin                                                                       |
| Alerting, scheduled reports, public dashboards | No: these run without a user session                                                 | Yes                                                                              |
| Works outside Grafana Cloud                    | No                                                                                   | Yes                                                                              |
| Settings                                       | `authenticationType: workloadIdentityFederation`, `wifIdentityMode: user` (or unset) | `authenticationType: workloadIdentityFederation`, `wifIdentityMode: application` |

`authenticationType: workloadIdentityFederationApp` is also accepted as an alias for application mode. The config editor shows a data source saved with the alias in application mode, and saves it in the form above.

### Request flow

Application mode, handled entirely by this plugin:

```text
Plugin
   │  client ID + secret ──► IdP token URL (client credentials grant) ──► application access token (a JWT)
   │  JWT ──► Google STS (audience = pool provider) ──► [IAM Credentials, if a service account is set]
   ▼
Cloud Monitoring API (Authorization: Bearer <Google token>)
```

The plugin caches and refreshes the IdP and Google tokens.

In user mode, Grafana forwards the signed-in user's ID token, and Grafana Cloud exchanges it for a Google access token before the request reaches the plugin.

## 2. Create a WIF pool and provider in GCP

This section is the general reference for both modes. The IdP-specific values (issuer, audience, mapping, condition) are in [3.3](#33-gcp-provider-values-for-user-mode) for user mode. For application mode, [4.2](#42-set-up-google-cloud) walks through all of these steps with the values filled in.

Use one pool per IdP and per purpose. A pool is the trust boundary for `google.groups` principal sets, so two IdPs in one pool could each mint group principals for the other.

### 2.0 Collect the values

Write these down as you go. The rest of the guide refers to them by placeholder.

| Placeholder                         | Where it comes from                                                                            |
| ----------------------------------- | ---------------------------------------------------------------------------------------------- |
| `<TENANT_ID>`                       | Entra ID: **Overview → Directory (tenant) ID**                                                 |
| `<CLIENT_ID>`                       | Entra ID: the app registration's **Application (client) ID**. `<SSO_CLIENT_ID>` in user mode.  |
| `<SP_OBJECT_ID>`                    | Entra ID: **Enterprise applications → your app → Object ID**. Application mode only.           |
| `<GROUP_OBJECT_ID>`                 | Entra ID: the group's **Object ID**. User mode only.                                           |
| `<CLIENT_SECRET>`                   | Entra ID: the client secret's **Value**. Application mode only.                                |
| `<PROJECT_ID>` / `<PROJECT_NUMBER>` | GCP: the ID and number of the project that holds the pool                                      |
| `<MONITORED_PROJECT_ID>`            | GCP: the project whose metrics you query. It can be the same project as the pool's.            |
| `<POOL_ID>` / `<PROVIDER_ID>`       | GCP: IDs you choose in [2.2](#22-create-the-pool) and [2.3](#23-create-the-oidc-provider)      |
| `<SA_EMAIL>`                        | GCP: the service account's email, if you use impersonation ([2.4](#24-grant-access), option B) |

### 2.1 Prerequisites

In the project that holds the pool, enable these APIs (**APIs & Services → Library**):

- IAM API (`iam.googleapis.com`)
- Security Token Service API (`sts.googleapis.com`)
- IAM Service Account Credentials API (`iamcredentials.googleapis.com`), if you use service account impersonation

In the project you query, enable the Cloud Monitoring API (`monitoring.googleapis.com`).

You need:

- `roles/iam.workloadIdentityPoolAdmin` on the pool's project, to create the pool and provider;
- `roles/resourcemanager.projectIamAdmin` on the monitored project, to grant direct access, or `roles/iam.serviceAccountAdmin` on the service account, to allow impersonation.

Record the pool project's **ID** and **number**. Principals and provider names use the number:

```bash
gcloud projects describe <PROJECT_ID> --format='value(projectNumber)'
```

### 2.2 Create the pool

In the console:

1. Go to **IAM & Admin → Workload Identity Federation → Create pool**.
2. Enter a name and a pool ID (`<POOL_ID>`), then continue to the provider step. You can create the provider there, or add it afterwards with **Add provider**.

Or run:

```bash
gcloud iam workload-identity-pools create <POOL_ID> \
  --project=<PROJECT_ID> --location=global \
  --display-name="<display name, 32 characters max>" \
  --description="<purpose, owner, and when it can be deleted>"
```

A deleted pool stays soft-deleted for 30 days, and its ID can't be reused during that time. Don't reuse an ID that Terraform or another environment will create.

### 2.3 Create the OIDC provider

In the console:

1. Open the pool and select **Add provider → OpenID Connect (OIDC)**.
2. Enter a name and a provider ID (`<PROVIDER_ID>`).
3. Set **Issuer (URL)** to `<ISSUER_URI>`.
4. Under **Audiences**, choose **Allowed audiences** and enter `<AUDIENCE>`. Don't keep the default audience: it is the provider's own resource URL, which doesn't match an Entra token's `aud` claim.
5. Under **Configure provider attributes**, add the attribute mapping, then the attribute condition.
6. Save.

Or run:

```bash
gcloud iam workload-identity-pools providers create-oidc <PROVIDER_ID> \
  --project=<PROJECT_ID> --location=global \
  --workload-identity-pool=<POOL_ID> \
  --issuer-uri="<ISSUER_URI>" \
  --allowed-audiences="<AUDIENCE>" \
  --attribute-mapping="<MAPPING>" \
  --attribute-condition="<CONDITION>"
```

- **Issuer URI:** STS fetches `<ISSUER_URI>/.well-known/openid-configuration` and checks that the token's `iss` claim matches it exactly.
- **Allowed audiences:** the token's `aud` claim must be one of these. This is the IdP-side audience, such as an Entra client ID. It is not the provider resource name.
- **Attribute condition:** always set one. Without it, any token the issuer signs for that audience is accepted, which for Entra ID is any token for that app. Put the real GUIDs in the condition: placeholder text is compared literally.

Check the result. Pass the project **ID** here, not the number:

```bash
gcloud iam workload-identity-pools providers describe <PROVIDER_ID> \
  --project=<PROJECT_ID> --location=global --workload-identity-pool=<POOL_ID> \
  --format=json | jq '{name, state, attributeMapping, attributeCondition, oidc}'
```

The `name` field is the value for the data source's **Workload Identity Pool Provider** setting:

```text
projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/providers/<PROVIDER_ID>
```

### 2.4 Grant access

Pick one of the two options.

**Option A: grant the role directly to the principal (no service account).** This is simpler, and there's one less hop.

```bash
gcloud projects add-iam-policy-binding <MONITORED_PROJECT_ID> \
  --role=roles/monitoring.viewer --condition=None \
  --member="<PRINCIPAL>"
```

**Option B: impersonate a service account.** Use this when users already manage access through a service account.

To create the service account in the console, go to **IAM & Admin → Service Accounts → Create service account**, record its email (`<SA_EMAIL>`), and grant it **Monitoring Viewer** on the monitored project. Then grant the principal **Workload Identity User** on it, as in the second command below. Or run both commands:

```bash
# The service account can read Cloud Monitoring.
gcloud projects add-iam-policy-binding <MONITORED_PROJECT_ID> \
  --role=roles/monitoring.viewer --condition=None \
  --member="serviceAccount:<SA_EMAIL>"

# The federated principal can impersonate the service account.
gcloud iam service-accounts add-iam-policy-binding <SA_EMAIL> \
  --project=<SA_PROJECT_ID> \
  --role=roles/iam.workloadIdentityUser \
  --member="<PRINCIPAL>"
```

Don't create a key for the service account. `<PRINCIPAL>` is a `principal://…/subject/<SUBJECT>` for one identity, or a `principalSet://…/group/<GROUP_ID>` for a group. The subject must match the value of `google.subject` exactly. Avoid granting the whole pool (`principalSet://…/*`).

`roles/monitoring.viewer` covers the health check (`monitoring.metricDescriptors.list`) and queries (`monitoring.timeSeries.list`).

IAM changes can take several minutes to take effect. A 403 right after a change usually goes away on its own.

## 3. WIF - user mode

In user mode, the identity of the user signed in to Grafana is federated. Grafana must sign users in through an OIDC provider (here, Entra ID) so that it holds an ID token for each user.

- It works only in **Grafana Cloud**. Grafana Cloud does the STS exchange (see [Grafana Cloud](#6-grafana-cloud)); the plugin doesn't. Outside Cloud, there is nothing to exchange the token, so you can't test user mode locally.
- It doesn't work for alert rules, scheduled reports or public dashboards, because those have no user session. The config editor shows a warning about this.
- Each user's access comes from their own identity, mapped to IAM by subject or group.

### 3.1 Create the app registration for user mode on Azure

This app is the one Grafana uses for Entra ID sign-in. The ID tokens it issues are what gets federated.

1. In the [Microsoft Entra admin center](https://entra.microsoft.com/), go to **Identity → Applications → App registrations → New registration**.
2. Enter a name, choose **Accounts in this organizational directory only**, and add a **Web** redirect URI: `https://<GRAFANA_HOST>/login/azuread`.
3. On **Overview**, record the **Application (client) ID** (`<SSO_CLIENT_ID>`) and the **Directory (tenant) ID** (`<TENANT_ID>`).
4. Under **Certificates & secrets**, create a client secret and copy its **Value**.
5. Under **Token configuration → Add groups claim**, choose **Groups assigned to the application** (or Security groups) and emit **Group ID** in the ID token. Entra ID puts group object IDs, not names, in the `groups` claim. "Groups assigned to the application" avoids the groups overage behaviour: a user in too many groups gets a `_claim_names` reference instead of a `groups` claim, and the attribute condition fails.
6. Under **API permissions**, make sure the delegated `openid`, `email` and `profile` permissions are granted.
7. If you chose "Groups assigned to the application", go to **Enterprise applications → your app → Users and groups** and assign the test group. Record the group's **Object ID** (`<GROUP_OBJECT_ID>`).

Then configure Grafana's Entra ID sign-in (**Administration → Authentication → Azure AD / Microsoft Entra ID**) with `<SSO_CLIENT_ID>`, the secret, and the tenant's v2.0 authorize and token URLs. See the [Grafana Entra ID OAuth docs](https://grafana.com/docs/grafana/latest/setup-grafana/configure-access/configure-authentication/azuread/).

### 3.2 How the ID token looks

Entra ID v2.0 ID tokens carry:

| Claim    | Value                                                    |
| -------- | -------------------------------------------------------- |
| `iss`    | `https://login.microsoftonline.com/<TENANT_ID>/v2.0`     |
| `aud`    | `<SSO_CLIENT_ID>`                                        |
| `tid`    | `<TENANT_ID>`                                            |
| `sub`    | Pairwise subject, unique to this app                     |
| `oid`    | The user's object ID, the same across apps in the tenant |
| `groups` | Group object IDs, as configured in step 5                |

To check them, decode a token at [jwt.ms](https://jwt.ms). Use only test accounts there.

### 3.3 GCP provider values for user mode

| Setting             | Value                                                                                                                                  |
| ------------------- | -------------------------------------------------------------------------------------------------------------------------------------- |
| Issuer URI          | `https://login.microsoftonline.com/<TENANT_ID>/v2.0`                                                                                   |
| Allowed audiences   | `<SSO_CLIENT_ID>`                                                                                                                      |
| Attribute mapping   | `google.subject=assertion.sub,google.groups=assertion.groups,attribute.tid=assertion.tid`                                              |
| Attribute condition | `assertion.tid == '<TENANT_ID>' && '<GROUP_OBJECT_ID>' in assertion.groups`                                                            |
| IAM principal       | `principalSet://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/group/<GROUP_OBJECT_ID>` |

Grant access to the group, not to individual subjects, so that new users need only a group membership.

### 3.4 Configure the data source

| Field                           | Value                                                                                                |
| ------------------------------- | ---------------------------------------------------------------------------------------------------- |
| Authentication                  | Workload Identity Federation                                                                         |
| Workload Identity Pool Provider | `projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/providers/<PROVIDER_ID>` |
| Service account email           | Empty for direct access, or `<SA_EMAIL>` for option B                                                |
| Default project                 | `<MONITORED_PROJECT_ID>`                                                                             |
| Identity mode                   | **User**                                                                                             |

Sign in to Grafana through Entra ID (not a Grafana.com or basic-auth login), then select **Save & test**.

## 4. WIF - application mode

In application mode, an IdP application is federated instead of a user. The plugin gets the application's token itself with the client credentials grant, so the data source works with no one signed in: for alert rules, recording rules, scheduled reports and public dashboards.

- Every user of the data source has the application's access. Grant only what the dashboards and alerts need.
- It works in Grafana Cloud and in any other Grafana, including your local one.
- The client secret is stored in `secureJsonData.wifIdpClientSecret`. Entra ID secrets expire (24 months at most), so note the expiry date somewhere.

### 4.1 Create the app registration for application mode on Azure

This is a separate app from the sign-in app in user mode. It needs no redirect URI.

1. In the [Microsoft Entra admin center](https://entra.microsoft.com/), go to **Identity → Applications → App registrations → New registration**.
2. Enter a name, choose **Accounts in this organizational directory only**, and select **Register**.
3. On **Overview**, record the **Application (client) ID** (`<CLIENT_ID>`) and the **Directory (tenant) ID** (`<TENANT_ID>`).
4. Under **Certificates & secrets → Client secrets**, create a secret. Copy its **Value** (`<CLIENT_SECRET>`), not its **Secret ID**. The Value is shown only once.
5. Under **Expose an API**, set the **Application ID URI** to `api://<CLIENT_ID>`. The client credentials grant asks for a token for this app's own API, and the scope `api://<CLIENT_ID>/.default` is built from this URI.
6. Under **Manifest**, set `requestedAccessTokenVersion` to `2` (it is `api.requestedAccessTokenVersion` in the newer manifest view). See below for why.
7. Go to **Identity → Applications → Enterprise applications → your app → Overview** and record its **Object ID** (`<SP_OBJECT_ID>`). This is the service principal's object ID. It is **not** the object ID shown on the app registration page, and using the wrong one is a common mistake.

If tenant policy requires assignment or admin consent before a token is issued, ask your Entra administrator to set that up.

**Why token version 2 matters.** The version sets the `iss` and `aud` claims, and the GCP provider has to match both:

| `requestedAccessTokenVersion` | `iss`                                                | `aud`               |
| ----------------------------- | ---------------------------------------------------- | ------------------- |
| `2` (recommended)             | `https://login.microsoftonline.com/<TENANT_ID>/v2.0` | `<CLIENT_ID>`       |
| unset / `1`                   | `https://sts.windows.net/<TENANT_ID>/`               | `api://<CLIENT_ID>` |

The rest of this guide assumes version 2. If the version changes later, every token is refused until the provider is updated.

For an application token, `oid` and `sub` are both the service principal's object ID.

### 4.2 Set up Google Cloud

This walks through [section 2](#2-create-a-wif-pool-and-provider-in-gcp) with the application mode values filled in. Use the values you recorded in [4.1](#41-create-the-app-registration-for-application-mode-on-azure).

**Step 1: enable the APIs.** In the console, select the project and go to **APIs & Services → Library**. Enable:

- Cloud Monitoring API
- IAM API
- IAM Service Account Credentials API (needed only for option B in step 6)
- Security Token Service API

Record the project's **ID** (`<PROJECT_ID>`) and **number** (`<PROJECT_NUMBER>`).

**Step 2 (option B only): create the service account.** Skip this step if you grant access directly to the federated principal (option A in step 6).

1. Go to **IAM & Admin → Service Accounts → Create service account**.
2. Create the service account and record its email (`<SA_EMAIL>`).
3. Grant it **Monitoring Viewer** (`roles/monitoring.viewer`) on the monitored project.

Don't create a key for it.

**Step 3: create the pool.** Go to **IAM & Admin → Workload Identity Federation → Create pool**, and enter a name and a pool ID (`<POOL_ID>`).

**Step 4: add the OIDC provider.** In the pool, select **Add provider → OpenID Connect (OIDC)**, enter a provider ID (`<PROVIDER_ID>`), and set:

| Setting             | Value                                                                 |
| ------------------- | --------------------------------------------------------------------- |
| Issuer (URL)        | `https://login.microsoftonline.com/<TENANT_ID>/v2.0`                  |
| Allowed audiences   | `<CLIENT_ID>`                                                         |
| Attribute mapping   | `google.subject` = `assertion.oid`, `attribute.tid` = `assertion.tid` |
| Attribute condition | `assertion.tid == '<TENANT_ID>' && assertion.oid == '<SP_OBJECT_ID>'` |

Choose **Allowed audiences**, not the default audience. The default is the provider's own resource URL, which doesn't match the Entra token's `aud` claim.

The condition lets in only one identity: your service principal, from your tenant. You can also add `&& assertion.azp == '<CLIENT_ID>'`, which pins the app that requested the token. With the client credentials grant, that's the same app.

Replace the placeholders in the condition with the real GUIDs before you save. Google compares the claims to the literal strings, so a leftover placeholder makes every token fail.

Or create the pool and provider with `gcloud`:

```bash
gcloud iam workload-identity-pools create <POOL_ID> \
  --project=<PROJECT_ID> --location=global \
  --display-name="<display name, 32 characters max>"

gcloud iam workload-identity-pools providers create-oidc <PROVIDER_ID> \
  --project=<PROJECT_ID> --location=global --workload-identity-pool=<POOL_ID> \
  --issuer-uri="https://login.microsoftonline.com/<TENANT_ID>/v2.0" \
  --allowed-audiences="<CLIENT_ID>" \
  --attribute-mapping="google.subject=assertion.oid,attribute.tid=assertion.tid" \
  --attribute-condition="assertion.tid == '<TENANT_ID>' && assertion.oid == '<SP_OBJECT_ID>'"
```

**Step 5: check the provider.** Pass the project **ID** here, not the number:

```bash
gcloud iam workload-identity-pools providers describe <PROVIDER_ID> \
  --project=<PROJECT_ID> --location=global --workload-identity-pool=<POOL_ID> \
  --format=json | jq '{name, state, attributeMapping, attributeCondition, oidc}'
```

The `name` field is the data source's **Workload Identity Pool Provider** value:

```text
projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/providers/<PROVIDER_ID>
```

There are two different audiences. The provider's **allowed audience** (`<CLIENT_ID>`) must match the Entra token's `aud` claim. The provider resource name above is the audience the plugin sends to Google STS.

**Step 6: grant access.** Both options use the same federated principal, which matches the `google.subject = assertion.oid` mapping:

```text
principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/subject/<SP_OBJECT_ID>
```

Option A, direct access. Leave **Service account email** empty in the data source.

```bash
gcloud projects add-iam-policy-binding <MONITORED_PROJECT_ID> \
  --role=roles/monitoring.viewer --condition=None \
  --member="principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/subject/<SP_OBJECT_ID>"
```

Option B, service account impersonation (the service account from step 2). Set **Service account email** to `<SA_EMAIL>` in the data source.

```bash
gcloud iam service-accounts add-iam-policy-binding <SA_EMAIL> \
  --project=<PROJECT_ID> \
  --role=roles/iam.workloadIdentityUser \
  --member="principal://iam.googleapis.com/projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/subject/<SP_OBJECT_ID>"
```

IAM changes can take several minutes to take effect.

### 4.3 Configure the data source

| Field                           | Value                                                                                                |
| ------------------------------- | ---------------------------------------------------------------------------------------------------- |
| Authentication                  | Workload Identity Federation                                                                         |
| Workload Identity Pool Provider | `projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/providers/<PROVIDER_ID>` |
| Service account email           | Empty for direct access, or `<SA_EMAIL>` for option B                                                |
| Default project                 | `<MONITORED_PROJECT_ID>`                                                                             |
| Identity mode                   | **Application**                                                                                      |
| Identity provider token URL     | `https://login.microsoftonline.com/<TENANT_ID>/oauth2/v2.0/token`                                    |
| Client ID                       | `<CLIENT_ID>`                                                                                        |
| Client secret                   | `<CLIENT_SECRET>`                                                                                    |
| Scopes                          | `api://<CLIENT_ID>/.default`                                                                         |

Select **Save & test**. Then check that both a query and an alert rule work.

The token URL and the issuer look alike, and mixing them up is the most common setup error:

```text
Token URL (data source):  https://login.microsoftonline.com/<TENANT_ID>/oauth2/v2.0/token
Issuer URI (GCP):         https://login.microsoftonline.com/<TENANT_ID>/v2.0
```

To provision the data source instead, put a file in `provisioning/datasources/`. Keep the secret in an environment variable, and don't commit the file with real values:

```yaml
apiVersion: 1
datasources:
  - name: Google Cloud Monitoring (WIF application)
    type: stackdriver
    jsonData:
      authenticationType: workloadIdentityFederation
      wifIdentityMode: application
      oauthPassThru: false
      workloadIdentityPoolProvider: projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/providers/<PROVIDER_ID>
      # wifServiceAccountEmail: <SA_EMAIL>   # option B only
      defaultProject: <MONITORED_PROJECT_ID>
      wifIdpTokenUrl: https://login.microsoftonline.com/<TENANT_ID>/oauth2/v2.0/token
      wifIdpClientId: <CLIENT_ID>
      wifIdpScopes:
        - api://<CLIENT_ID>/.default
    secureJsonData:
      wifIdpClientSecret: $GCM_WIF_CLIENT_SECRET
```

### 4.4 Test the chain without Grafana

This script runs the same three calls the plugin makes. It shows which hop fails and doesn't print tokens. Fill in the variables first. With option B, a service account, it tests only the federated token, not the impersonation.

```bash
TENANT_ID=<TENANT_ID>
CLIENT_ID=<CLIENT_ID>
PROVIDER_NAME=projects/<PROJECT_NUMBER>/locations/global/workloadIdentityPools/<POOL_ID>/providers/<PROVIDER_ID>
PROJECT=<MONITORED_PROJECT_ID>
read -rsp "Client secret: " SECRET; echo

# 1. Entra ID, client credentials grant
ENTRA=$(curl -sS "https://login.microsoftonline.com/${TENANT_ID}/oauth2/v2.0/token" \
  --data-urlencode "client_id=${CLIENT_ID}" \
  --data-urlencode "scope=api://${CLIENT_ID}/.default" \
  --data-urlencode "grant_type=client_credentials" \
  --data-urlencode "client_secret@-" <<<"$SECRET" | jq -r '.access_token // error(.error_description)')
unset SECRET

# 2. Google STS exchange
STS=$(curl -sS https://sts.googleapis.com/v1/token \
  --data-urlencode "grant_type=urn:ietf:params:oauth:grant-type:token-exchange" \
  --data-urlencode "audience=//iam.googleapis.com/${PROVIDER_NAME}" \
  --data-urlencode "requested_token_type=urn:ietf:params:oauth:token-type:access_token" \
  --data-urlencode "scope=https://www.googleapis.com/auth/cloud-platform" \
  --data-urlencode "subject_token_type=urn:ietf:params:oauth:token-type:jwt" \
  --data-urlencode "subject_token@-" <<<"$ENTRA" | jq -r '.access_token // error(.error_description)')

# 3. Cloud Monitoring, expect 200
curl -sS -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer ${STS}" \
  "https://monitoring.googleapis.com/v3/projects/${PROJECT}/metricDescriptors?pageSize=1"
```

To check the token URL without sending credentials, run `curl -s -o /dev/null -w '%{http_code}\n' -X POST -d '' '<TOKEN_URL>'`. The result `400` means the endpoint exists (Entra ID complains about the missing client ID); `404` means the URL is wrong.

### 4.5 Okta

The plugin also supports an Okta service app: the token URL is `https://<ORG>.okta.com/oauth2/<AUTHORIZATION_SERVER_ID>/v1/token`, and the scope is a custom scope on that authorization server. The issuer URI is the authorization server's issuer, and the allowed audience is its audience. Okta application mode has not been tested end to end yet. Update this section once it has.

## 5. Test locally

Only application mode can be tested locally. See [CONTRIBUTING.md](CONTRIBUTING.md) for the general setup.

```bash
npm install
mage -v buildAll   # backend for all platforms; Docker on Apple silicon needs linux/arm64
npm run dev        # frontend in watch mode
npm run server     # Grafana at http://localhost:3000 with this plugin loaded in place of the core plugin
```

After rebuilding the backend, restart Grafana (`docker compose restart grafana`) so the new plugin binary is loaded.

Two temporary changes are needed. **Don't commit them.**

1. **Show the WIF option.** `isCloud()` in [src/utils.ts](src/utils.ts) hides WIF outside Grafana Cloud. Make it return `true` locally:

   ```ts
   export function isCloud(): boolean {
     return true; // LOCAL TESTING ONLY - do not commit
   }
   ```

2. **Fix the `jsxDEV` error with `npm run dev`.** In development mode, SWC compiles JSX to `jsxDEV` from `react/jsx-dev-runtime`, but Grafana provides only `react/jsx-runtime`. The config page then fails to load, with an error that mentions `jsxDEV`. In [webpack.config.ts](webpack.config.ts), set `development: false` under `jsc.transform.react`:

   ```ts
   transform: {
     react: {
       runtime: 'automatic',
       development: false, // LOCAL TESTING ONLY - do not commit
     },
   },
   ```

   `npm run build` (production mode) doesn't need this.

Before you commit, check that `git diff src/utils.ts webpack.config.ts` is empty, or run `git restore src/utils.ts webpack.config.ts`.

## 6. Grafana Cloud

In Grafana Cloud, requests pass through a Cloud-only authentication step before they reach the plugin. It doesn't run in a local Grafana, so the same configuration can behave differently in Cloud and locally.

- **User mode:** Grafana Cloud exchanges the signed-in user's ID token for a Google access token. If there is no ID token, the request fails with `missing OIDC identity token; sign in through your OIDC/SSO provider so Grafana can forward one for Workload Identity Federation`. This happens when the user didn't sign in through an OIDC provider, and for alert rules.
- **Application mode:** the request reaches the plugin unchanged, and the plugin does the exchange itself.

Other things that differ in Cloud:

- **Network:** the plugin calls the token URL, STS and IAM Credentials directly, not through Private Data Source Connect (PDC). The IdP's token endpoint must be reachable on the public internet. Entra ID and Okta are.
- **`oauthPassThru`:** in application mode it must be `false`. The config editor sets this, but check it when you create the data source through the API.
- **Frontend caching:** after a new plugin version is deployed, the browser may keep the old frontend. Do a hard refresh if the Identity mode setting is missing.

## 7. Troubleshooting

In application mode, errors start with `Workload Identity Federation (application) could not get a Google access token:`. Find the innermost cause in the message, then look it up below.

When a service account is set, the message starts with `Post "https://iamcredentials.googleapis.com/…:generateAccessToken"` even when an earlier step failed. Google's library wraps the earlier error inside the error for the impersonation request, so read past that part.

| Error contains                                                                                                          | Cause                                                                                                                                          | Fix                                                                                                                                                                                |
| ----------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `fetching application token from identity provider: … 404 Not Found`                                                    | The token URL path is wrong                                                                                                                    | Use `https://login.microsoftonline.com/<TENANT_ID>/oauth2/v2.0/token`. Common mistakes: pasting the issuer (`…/v2.0`), leaving out `/oauth2`, writing `oauth` instead of `oauth2`. |
| `refusing redirect …`                                                                                                   | The token URL redirects to `http` or to another host. The plugin doesn't follow these redirects, because the request carries the client secret | Use the identity provider's token endpoint itself, not a URL that redirects to it                                                                                                  |
| `AADSTS7000215` (invalid client secret)                                                                                 | Wrong secret, often the Secret ID instead of the Value, or the secret has expired                                                              | Create a new secret and paste its Value                                                                                                                                            |
| `AADSTS700016` (application not found)                                                                                  | The client ID doesn't exist in this tenant                                                                                                     | Check the client ID and the tenant ID in the token URL                                                                                                                             |
| `AADSTS500011` (resource principal not found) or `AADSTS70011` (invalid scope)                                          | Wrong scope, or no Application ID URI                                                                                                          | Set **Expose an API → Application ID URI** to `api://<CLIENT_ID>` and use the scope `api://<CLIENT_ID>/.default`                                                                   |
| STS `invalid_grant`, audience doesn't match                                                                             | The token's `aud` isn't in the provider's allowed audiences                                                                                    | With v1 tokens, `aud` is `api://<CLIENT_ID>`. Set `requestedAccessTokenVersion` to `2`, or fix the allowed audiences.                                                              |
| STS `invalid_grant`, issuer doesn't match                                                                               | v1 token (`iss` is `https://sts.windows.net/<TENANT_ID>/`), but the provider expects v2.0, or the other way round                              | Make the token version and the issuer URI match                                                                                                                                    |
| STS: the credential is rejected by the attribute condition                                                              | The token doesn't satisfy the condition                                                                                                        | Check that the condition uses the service principal object ID (from Enterprise applications), not the app registration object ID, and that no placeholder text is left in it       |
| `generateAccessToken`: 403, `iam.serviceAccounts.getAccessToken` denied                                                 | The principal can't impersonate the service account                                                                                            | Grant `roles/iam.workloadIdentityUser` on the service account to the exact principal, or wait for IAM to take effect                                                               |
| `403 Forbidden: Permission denied` from Cloud Monitoring                                                                | No `roles/monitoring.viewer` on the default project, or IAM hasn't taken effect yet                                                            | Grant the role to the principal (option A) or to the service account (option B). Wait a few minutes.                                                                               |
| `Workload Identity Federation (application) is not configured correctly: … requires … to be configured`                 | A required application mode field is empty                                                                                                     | Fill in the fields the message lists                                                                                                                                               |
| `Default project is required …`                                                                                         | No default project                                                                                                                             | Set **Default project**                                                                                                                                                            |
| Cloud: `missing OIDC identity token …`                                                                                  | User mode without an OIDC sign-in, or an alert rule in user mode.                                                                              | See [Grafana Cloud](#6-grafana-cloud)                                                                                                                                              |
| Cloud: `token exchange failed: check that the configured identity provider matches the workload identity pool provider` | STS refused the user's ID token in user mode                                                                                                   | Check the allowed audience (the SSO app's client ID), the issuer, and that the `groups` claim includes the group in the condition                                                  |
| No WIF option in the authentication list locally                                                                        | `isCloud()` is `false` outside Grafana Cloud                                                                                                   | See [Test locally](#5-test-locally)                                                                                                                                                |
| Config page fails to load with `npm run dev`, error mentions `jsxDEV`                                                   | SWC development mode                                                                                                                           | See [Test locally](#5-test-locally)                                                                                                                                                |

You can find which hop fails without Grafana by using the script in [4.4](#44-test-the-chain-without-grafana).

## 8. Clean up

Remove test resources when you're done:

```bash
# IAM bindings
gcloud projects remove-iam-policy-binding <MONITORED_PROJECT_ID> \
  --role=roles/monitoring.viewer --condition=None --member="<PRINCIPAL>"
gcloud iam service-accounts remove-iam-policy-binding <SA_EMAIL> \
  --project=<SA_PROJECT_ID> --role=roles/iam.workloadIdentityUser --member="<PRINCIPAL>"   # option B

# Pool (also deletes its providers; soft-deleted for 30 days)
gcloud iam workload-identity-pools delete <POOL_ID> --project=<PROJECT_ID> --location=global
```

In Entra ID, delete the client secret, or the whole app registration if no one else uses it.
