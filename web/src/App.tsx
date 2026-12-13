import { Navigate, Route, Routes } from 'react-router-dom'
import { AuthProvider, useAuth } from './auth'
import Layout, { RequireAuth } from './components/Layout'
import LoginPage from './pages/LoginPage'
import ConnectionsPage from './pages/ConnectionsPage'
import PluginsPage from './pages/PluginsPage'

function RootRedirect() {
  const { token, loading } = useAuth()
  if (loading) {
    return (
      <div className="flex min-h-screen items-center justify-center text-sm text-slate-500">
        Загрузка…
      </div>
    )
  }
  return <Navigate to={token ? '/connections' : '/login'} replace />
}

export default function App() {
  return (
    <AuthProvider>
      <Routes>
        <Route path="/login" element={<LoginPage />} />
        <Route
          path="/connections"
          element={
            <RequireAuth>
              <Layout>
                <ConnectionsPage />
              </Layout>
            </RequireAuth>
          }
        />
        <Route
          path="/plugins"
          element={
            <RequireAuth>
              <Layout>
                <PluginsPage />
              </Layout>
            </RequireAuth>
          }
        />
        <Route path="/" element={<RootRedirect />} />
        <Route path="*" element={<RootRedirect />} />
      </Routes>
    </AuthProvider>
  )
}
