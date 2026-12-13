const API_BASE = '/api/v1'
const TOKEN_KEY = 'sellerok.token'
const WORKSPACE_KEY = 'sellerok.workspace_id'
const EMAIL_KEY = 'sellerok.email'

/* ------------------------------------------------------------------ */
/* Types                                                               */
/* ------------------------------------------------------------------ */

export type Marketplace = 'ozon' | string

export type SyncEntity = 'orders' | 'stocks'

export type SyncStatus = 'idle' | 'running' | 'success' | 'failed' | 'paused'

export interface User {
  id: string
  email: string
  full_name?: string
  workspace_id: string
  created_at: string
}

export interface TokenResponse {
  token: string
  expires_at: string
  user_id: string
  workspace_id: string
  email: string
  user: User
}

export interface MeResponse {
  user_id: string
  workspace_id: string
  email: string
}

export interface SyncCursor {
  entity: SyncEntity
  status: SyncStatus
  last_error?: string
  last_synced_at?: string
  failure_count: number
  items_processed: number
}

export interface Connection {
  id: string
  marketplace: Marketplace
  title: string
  client_id?: string
  status: string
  key_fingerprint: string
  created_at: string
  sync: SyncCursor[]
}

export interface ConnectionsResponse {
  workspace_id: string
  connections: Connection[]
}

export interface CreateConnectionRequest {
  marketplace: 'ozon'
  title: string
  client_id?: string
  api_key: string
  client_secret?: string
}

export interface CreateConnectionResponse {
  id: string
  workspace_id: string
  marketplace: Marketplace
  title: string
  client_id?: string
  status: string
  key_fingerprint: string
  sync_cursors_created: number
}

export type PluginConfig = Record<string, unknown>

export interface Plugin {
  code: string
  name: string
  version: string
  description: string
  registered: boolean
  is_public: boolean
  enabled: boolean
  config?: PluginConfig
  expires_at?: string
  activated_at?: string
}

export interface PluginsResponse {
  workspace_id: string
  plugins: Plugin[]
}

export interface EnablePluginRequest {
  config?: PluginConfig
  expires_at?: string
}

export interface RegisterRequest {
  email: string
  password: string
  full_name?: string
  workspace_name?: string
}

export interface LoginRequest {
  email: string
  password: string
}

/* ------------------------------------------------------------------ */
/* Errors                                                              */
/* ------------------------------------------------------------------ */

export class ApiError extends Error {
  status: number
  code: string

  constructor(status: number, code: string, message: string) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
  }
}

interface ApiErrorBody {
  error?: string
  code?: string
}

/* ------------------------------------------------------------------ */
/* Token storage                                                       */
/* ------------------------------------------------------------------ */

export function getToken(): string | null {
  try {
    return localStorage.getItem(TOKEN_KEY)
  } catch {
    return null
  }
}

export function setToken(token: string): void {
  try {
    localStorage.setItem(TOKEN_KEY, token)
  } catch {
    /* storage unavailable — ignore */
  }
}

export function clearToken(): void {
  try {
    localStorage.removeItem(TOKEN_KEY)
    localStorage.removeItem(WORKSPACE_KEY)
    localStorage.removeItem(EMAIL_KEY)
  } catch {
    /* storage unavailable — ignore */
  }
}

export function getStoredWorkspaceId(): string | null {
  try {
    return localStorage.getItem(WORKSPACE_KEY)
  } catch {
    return null
  }
}

export function setStoredWorkspaceId(workspaceId: string): void {
  try {
    localStorage.setItem(WORKSPACE_KEY, workspaceId)
  } catch {
    /* ignore */
  }
}

export function getStoredEmail(): string | null {
  try {
    return localStorage.getItem(EMAIL_KEY)
  } catch {
    return null
  }
}

export function setStoredEmail(email: string): void {
  try {
    localStorage.setItem(EMAIL_KEY, email)
  } catch {
    /* ignore */
  }
}

/* ------------------------------------------------------------------ */
/* Core request                                                        */
/* ------------------------------------------------------------------ */

interface RequestOptions {
  method?: string
  body?: unknown
}

export async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const { method = 'GET', body } = options
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
  }

  const token = getToken()
  if (token) {
    headers.Authorization = `Bearer ${token}`
  }

  let response: Response
  try {
    response = await fetch(`${API_BASE}${path}`, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch {
    throw new ApiError(0, 'network_error', 'Не удалось связаться с сервером. Проверьте соединение.')
  }

  if (response.status === 401) {
    clearToken()
    window.location.assign('/login')
    throw new ApiError(401, 'unauthorized', 'Сессия истекла. Войдите снова.')
  }

  const raw = await response.text()
  let parsed: unknown = undefined
  if (raw) {
    try {
      parsed = JSON.parse(raw)
    } catch {
      parsed = undefined
    }
  }

  if (!response.ok) {
    const errorBody = (parsed ?? {}) as ApiErrorBody
    const message =
      typeof errorBody.error === 'string' && errorBody.error
        ? errorBody.error
        : response.statusText || `Ошибка запроса (${response.status})`
    const code = typeof errorBody.code === 'string' && errorBody.code ? errorBody.code : 'unknown_error'
    throw new ApiError(response.status, code, message)
  }

  return parsed as T
}

/* ------------------------------------------------------------------ */
/* Typed endpoints                                                     */
/* ------------------------------------------------------------------ */

export function register(payload: RegisterRequest): Promise<TokenResponse> {
  return request<TokenResponse>('/auth/register', { method: 'POST', body: payload })
}

export function login(payload: LoginRequest): Promise<TokenResponse> {
  return request<TokenResponse>('/auth/login', { method: 'POST', body: payload })
}

export function me(): Promise<MeResponse> {
  return request<MeResponse>('/auth/me')
}

export function listConnections(): Promise<ConnectionsResponse> {
  return request<ConnectionsResponse>('/connections')
}

export function createConnection(payload: CreateConnectionRequest): Promise<CreateConnectionResponse> {
  return request<CreateConnectionResponse>('/connections', { method: 'POST', body: payload })
}

export function listPlugins(): Promise<PluginsResponse> {
  return request<PluginsResponse>('/plugins')
}

export function enablePlugin(code: string, payload: EnablePluginRequest = {}): Promise<Plugin> {
  return request<Plugin>(`/plugins/${encodeURIComponent(code)}/enable`, { method: 'POST', body: payload })
}

export function disablePlugin(code: string): Promise<Plugin> {
  return request<Plugin>(`/plugins/${encodeURIComponent(code)}/disable`, { method: 'POST', body: {} })
}
