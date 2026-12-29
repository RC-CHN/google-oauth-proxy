export interface AccountStatus {
  sub: string;
  email: string | null;
  expires_at: number;
  expires_in: number;
  dpop_bound: boolean;
  has_dpop_nonce: boolean;
  scope: string;
}

export interface AttemptStatus {
  attempt_id: string;
  status: string;
  redirect_uri: string;
  authorize_url: string | null;
  loopback_listening: boolean;
  expires_in: number;
  error: string | null;
}

export interface Status {
  version: string;
  configured: boolean;
  client_id_configured: boolean;
  client_secret_configured: boolean;
  scope: string;
  authenticated: boolean;
  has_stored_credential: boolean;
  plan_scope_granted: boolean;
  inference_tested: boolean;
  last_inference_tested_at: number | null;
  client_id_mismatch: boolean;
  account: AccountStatus | null;
  attempt: AttemptStatus | null;
  api_base: string;
  api_revision: string;
  custom_header_names: string[];
  models: string[];
  thinking_level: string;
  timeout: number;
  loopback_port: number;
  proxy_configured: boolean;
  api_key_configured: boolean;
}

export interface ConfigView {
  client_id: string;
  client_id_from_env: boolean;
  client_secret_configured: boolean;
  client_secret_from_env: boolean;
  scope: string;
  custom_headers: Record<string, string>;
  api_base: string;
  api_revision: string;
  loopback_port: number;
  proxy: string;
  timeout: number;
  thinking_level: string;
  models: string[];
  api_key_configured: boolean;
  api_key_from_env: boolean;
}

export interface ConfigUpdate {
  client_id: string;
  client_secret?: string;
  clear_client_secret: boolean;
  scope: string;
  custom_headers: Record<string, string>;
  api_base: string;
  api_revision: string;
  loopback_port: number;
  proxy: string;
  timeout: number;
  thinking_level: string;
  models: string[];
  api_key?: string;
  clear_api_key: boolean;
}

export interface LoginStarted {
  attempt_id: string;
  authorize_url: string;
  redirect_uri: string;
  loopback_listening: boolean;
  expires_in: number;
}

export interface LogoutResult {
  logged_out: boolean;
  local_deleted: boolean;
  revoked_remotely: boolean;
  detail: string;
}

export interface LogoutResponse {
  result: LogoutResult;
  status: Status;
}

export interface TestResult {
  model: string;
  preview: string;
}
