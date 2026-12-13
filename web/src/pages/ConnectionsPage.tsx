import { useCallback, useEffect, useState, type FormEvent } from 'react'
import {
  createConnection,
  listConnections,
  type Connection,
  type SyncCursor,
  type SyncEntity,
  type SyncStatus,
} from '../api/client'

const entityLabels: Record<SyncEntity, string> = {
  orders: 'Заказы',
  stocks: 'Остатки',
}

const statusLabels: Record<SyncStatus, string> = {
  idle: 'В очереди',
  running: 'Синхронизация…',
  success: 'Успешно',
  failed: 'Ошибка',
  paused: 'Пауза',
}

function statusClass(status: SyncStatus): string {
  if (status === 'failed' || status === 'paused') {
    return 'border-red-200 bg-red-50 text-red-700'
  }
  return 'border-emerald-200 bg-emerald-50 text-emerald-700'
}

function SyncBadge({ cursor }: { cursor: SyncCursor }) {
  const label = statusLabels[cursor.status] ?? cursor.status
  const isError = cursor.status === 'failed' || cursor.status === 'paused'

  return (
    <span
      className={`inline-flex max-w-full items-center gap-1 rounded-full border px-2 py-0.5 text-xs font-medium ${statusClass(
        cursor.status,
      )}`}
      title={isError && cursor.last_error ? cursor.last_error : undefined}
    >
      <span className="whitespace-nowrap">
        {entityLabels[cursor.entity] ?? cursor.entity}: {label}
      </span>
      {isError && cursor.last_error ? (
        <span className="max-w-[16rem] truncate font-normal opacity-80">{cursor.last_error}</span>
      ) : null}
    </span>
  )
}

function shorten(value: string, head = 8, tail = 6): string {
  if (!value) return '—'
  if (value.length <= head + tail + 1) return value
  return `${value.slice(0, head)}…${value.slice(-tail)}`
}

export default function ConnectionsPage() {
  const [connections, setConnections] = useState<Connection[]>([])
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)

  const [title, setTitle] = useState('')
  const [clientId, setClientId] = useState('')
  const [apiKey, setApiKey] = useState('')

  const [submitting, setSubmitting] = useState(false)
  const [banner, setBanner] = useState<{ kind: 'success' | 'error'; text: string } | null>(null)

  const load = useCallback(async () => {
    setLoading(true)
    setLoadError(null)
    try {
      const res = await listConnections()
      setConnections(res.connections ?? [])
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : 'Не удалось загрузить подключения')
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    setBanner(null)
    setSubmitting(true)

    try {
      await createConnection({
        marketplace: 'ozon',
        title: title.trim(),
        ...(clientId.trim() ? { client_id: clientId.trim() } : {}),
        api_key: apiKey.trim(),
      })
      setTitle('')
      setClientId('')
      setApiKey('')
      setBanner({ kind: 'success', text: 'Подключение успешно добавлено' })
      await load()
    } catch (err) {
      setBanner({
        kind: 'error',
        text: err instanceof Error ? err.message : 'Не удалось создать подключение',
      })
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div className="space-y-8">
      <div>
        <h1 className="text-xl font-semibold tracking-tight text-slate-900">Подключения</h1>
        <p className="mt-1 text-sm text-slate-500">Кабинеты маркетплейсов и состояние синхронизации.</p>
      </div>

      <section className="rounded-xl border border-slate-200 bg-white p-5 shadow-sm">
        <h2 className="mb-4 text-base font-semibold text-slate-900">Новое подключение</h2>

        <form onSubmit={handleSubmit} className="grid gap-4 sm:grid-cols-2">
          <div className="sm:col-span-1">
            <label htmlFor="title" className="mb-1 block text-sm font-medium text-slate-700">
              Название кабинета
            </label>
            <input
              id="title"
              type="text"
              required
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              className="w-full rounded-md border border-slate-300 px-3 py-2 text-sm outline-none transition focus:border-slate-900 focus:ring-1 focus:ring-slate-900"
              placeholder="Мой магазин"
            />
          </div>

          <div className="sm:col-span-1">
            <label htmlFor="clientId" className="mb-1 block text-sm font-medium text-slate-700">
              Client-Id
            </label>
            <input
              id="clientId"
              type="text"
              value={clientId}
              onChange={(e) => setClientId(e.target.value)}
              className="w-full rounded-md border border-slate-300 px-3 py-2 text-sm outline-none transition focus:border-slate-900 focus:ring-1 focus:ring-slate-900"
              placeholder="123456"
            />
          </div>

          <div className="sm:col-span-2">
            <label htmlFor="apiKey" className="mb-1 block text-sm font-medium text-slate-700">
              Api-Key
            </label>
            <input
              id="apiKey"
              type="password"
              required
              autoComplete="off"
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              className="w-full rounded-md border border-slate-300 px-3 py-2 text-sm outline-none transition focus:border-slate-900 focus:ring-1 focus:ring-slate-900"
              placeholder="••••••••••••"
            />
          </div>

          <div className="sm:col-span-2 flex items-center gap-3">
            <button
              type="submit"
              disabled={submitting}
              className="rounded-md bg-slate-900 px-4 py-2 text-sm font-medium text-white transition-colors hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-60"
            >
              {submitting ? 'Добавление…' : 'Добавить подключение'}
            </button>
            <span className="text-xs text-slate-400">Маркетплейс: Ozon</span>
          </div>
        </form>

        {banner ? (
          <div
            className={[
              'mt-4 rounded-md border px-3 py-2 text-sm',
              banner.kind === 'success'
                ? 'border-emerald-200 bg-emerald-50 text-emerald-700'
                : 'border-red-200 bg-red-50 text-red-700',
            ].join(' ')}
          >
            {banner.text}
          </div>
        ) : null}
      </section>

      <section>
        <div className="mb-3 flex items-center justify-between">
          <h2 className="text-base font-semibold text-slate-900">Список подключений</h2>
          <button
            type="button"
            onClick={() => void load()}
            className="rounded-md border border-slate-200 bg-white px-3 py-1.5 text-sm font-medium text-slate-700 transition-colors hover:bg-slate-100"
          >
            Обновить
          </button>
        </div>

        {loading ? (
          <div className="rounded-xl border border-slate-200 bg-white p-8 text-center text-sm text-slate-500">
            Загрузка…
          </div>
        ) : loadError ? (
          <div className="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-700">{loadError}</div>
        ) : connections.length === 0 ? (
          <div className="rounded-xl border border-dashed border-slate-300 bg-white p-10 text-center">
            <p className="text-sm font-medium text-slate-700">Подключений пока нет</p>
            <p className="mt-1 text-sm text-slate-500">
              Добавьте первый кабинет через форму выше, чтобы начать синхронизацию.
            </p>
          </div>
        ) : (
          <div className="overflow-x-auto rounded-xl border border-slate-200 bg-white shadow-sm">
            <table className="min-w-full divide-y divide-slate-200 text-sm">
              <thead className="bg-slate-50">
                <tr>
                  <th className="px-4 py-3 text-left font-medium text-slate-600">Название</th>
                  <th className="px-4 py-3 text-left font-medium text-slate-600">Маркетплейс</th>
                  <th className="px-4 py-3 text-left font-medium text-slate-600">Client-Id</th>
                  <th className="px-4 py-3 text-left font-medium text-slate-600">Отпечаток ключа</th>
                  <th className="px-4 py-3 text-left font-medium text-slate-600">Синхронизация</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-slate-200">
                {connections.map((conn) => (
                  <tr key={conn.id} className="transition-colors hover:bg-slate-50">
                    <td className="px-4 py-3 font-medium text-slate-900">{conn.title}</td>
                    <td className="px-4 py-3 text-slate-600">{conn.marketplace}</td>
                    <td className="px-4 py-3 text-slate-600">{conn.client_id || '—'}</td>
                    <td className="px-4 py-3 font-mono text-xs text-slate-600" title={conn.key_fingerprint}>
                      {shorten(conn.key_fingerprint)}
                    </td>
                    <td className="px-4 py-3">
                      {conn.sync && conn.sync.length > 0 ? (
                        <div className="flex flex-wrap gap-1.5">
                          {conn.sync.map((cursor) => (
                            <SyncBadge key={`${conn.id}-${cursor.entity}`} cursor={cursor} />
                          ))}
                        </div>
                      ) : (
                        <span className="text-slate-400">Нет данных</span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </div>
  )
}
