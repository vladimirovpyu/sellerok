import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react'
import {
  ApiError,
  clearToken,
  getStoredEmail,
  getStoredWorkspaceId,
  getToken,
  login as apiLogin,
  me as apiMe,
  register as apiRegister,
  setStoredEmail,
  setStoredWorkspaceId,
  setToken,
  type LoginRequest,
  type RegisterRequest,
} from './api/client'

interface AuthState {
  token: string | null
  workspaceId: string | null
  email: string | null
  loading: boolean
  signIn: (payload: LoginRequest) => Promise<void>
  signUp: (payload: RegisterRequest) => Promise<void>
  signOut: () => void
}

const AuthContext = createContext<AuthState | undefined>(undefined)

export function AuthProvider({ children }: { children: ReactNode }) {
  const [token, setTokenState] = useState<string | null>(() => getToken())
  const [workspaceId, setWorkspaceId] = useState<string | null>(() => getStoredWorkspaceId())
  const [email, setEmail] = useState<string | null>(() => getStoredEmail())
  const [loading, setLoading] = useState<boolean>(() => Boolean(getToken()))

  const signOut = useCallback(() => {
    clearToken()
    setTokenState(null)
    setWorkspaceId(null)
    setEmail(null)
    setLoading(false)
  }, [])

  useEffect(() => {
    const existing = getToken()
    if (!existing) {
      setLoading(false)
      return
    }

    let cancelled = false
    setLoading(true)

    apiMe()
      .then((res) => {
        if (cancelled) return
        setTokenState(existing)
        setWorkspaceId(res.workspace_id)
        setEmail(res.email)
        setStoredWorkspaceId(res.workspace_id)
        setStoredEmail(res.email)
      })
      .catch(() => {
        if (cancelled) return
        clearToken()
        setTokenState(null)
        setWorkspaceId(null)
        setEmail(null)
      })
      .finally(() => {
        if (cancelled) return
        setLoading(false)
      })

    return () => {
      cancelled = true
    }
  }, [])

  const applyToken = useCallback((res: { token: string; workspace_id: string; email: string }) => {
    setToken(res.token)
    setStoredWorkspaceId(res.workspace_id)
    setStoredEmail(res.email)
    setTokenState(res.token)
    setWorkspaceId(res.workspace_id)
    setEmail(res.email)
  }, [])

  const signIn = useCallback(
    async (payload: LoginRequest) => {
      const res = await apiLogin(payload)
      applyToken(res)
    },
    [applyToken],
  )

  const signUp = useCallback(
    async (payload: RegisterRequest) => {
      const res = await apiRegister(payload)
      applyToken(res)
    },
    [applyToken],
  )

  const value = useMemo<AuthState>(
    () => ({ token, workspaceId, email, loading, signIn, signUp, signOut }),
    [token, workspaceId, email, loading, signIn, signUp, signOut],
  )

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>
}

export function useAuth(): AuthState {
  const ctx = useContext(AuthContext)
  if (!ctx) {
    throw new Error('useAuth must be used within an AuthProvider')
  }
  return ctx
}

/** Maps an API error from an auth endpoint to a friendly Russian message. */
export function authErrorMessage(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 401) return 'Неверный email или пароль'
    if (err.status === 409) return 'Этот email уже зарегистрирован'
    if (err.status === 400) return err.message
    return err.message
  }
  if (err instanceof Error) return err.message
  return 'Неизвестная ошибка'
}
