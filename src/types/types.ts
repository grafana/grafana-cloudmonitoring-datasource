import { type DataQuery, type SelectableValue, type VariableWithMultiSupport } from '@grafana/data';
import { type DataSourceOptions, type DataSourceSecureJsonData } from '@grafana/google-sdk';

import { type MetricKind } from '../dataquery';

export interface CloudMonitoringVariableQuery extends DataQuery {
  selectedQueryType: string;
  selectedService: string;
  selectedMetricType: string;
  selectedSLOService: string;
  labelKey: string;
  projects: SelectableValue[];
  sloServices: SelectableValue[];
  projectName: string;
}

export interface VariableQueryData {
  selectedQueryType: string;
  metricDescriptors: MetricDescriptor[];
  selectedService: string;
  selectedMetricType: string;
  selectedSLOService: string;
  labels: string[];
  labelKey: string;
  metricTypes: Array<{ value: string; name: string }>;
  services: SelectableValue[];
  projects: SelectableValue[];
  sloServices: SelectableValue[];
  projectName: string;
  loading: boolean;
}

export interface Aggregation {
  crossSeriesReducer?: string;
  groupBys?: string[];
}

export interface CloudMonitoringOptions extends DataSourceOptions {
  gceDefaultProject?: string;
  enableSecureSocksProxy?: boolean;
  universeDomain?: string;
  oauthPassThru?: boolean;
  // Workload Identity Federation. 'user' (default) federates the signed-in user's token;
  // 'application' federates an application identity using the OAuth2 client credentials grant.
  wifIdentityMode?: WIFIdentityMode;
  wifIdpTokenUrl?: string;
  wifIdpClientId?: string;
  wifIdpScopes?: string[];
}

export type WIFIdentityMode = 'user' | 'application';

export interface CloudMonitoringSecureJsonData extends DataSourceSecureJsonData {
  wifIdpClientSecret?: string;
}

export interface MetricDescriptor {
  valueType: string;
  metricKind: MetricKind;
  type: string;
  unit: string;
  service: string;
  serviceShortName: string;
  displayName: string;
  description: string;
}

export interface CustomMetaData {
  perSeriesAligner?: string;
  alignmentPeriod?: string;
}

export interface PostResponse {
  results: Record<string, any>;
}

export interface CustomVariableModel extends VariableWithMultiSupport {
  type: 'custom';
}
