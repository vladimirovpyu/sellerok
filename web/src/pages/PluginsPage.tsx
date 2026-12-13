import { useEffect, useMemo, useState, type FormEvent } from 'react'
import {
  disablePlugin,
  enablePlugin,
  listPlugins,
  type Plugin,
  type PluginConfig,
} from '../api/client'

const MASK = '****'
const SECRET_PLACEHOLDER = '•••• (сохранён, оставьте пустым чтобы не менять)'
const TG_PLUGIN_CODE = 'tg_notifier'
const FLOAT_KEYS = new Set(['bot_token', 'chat_id', 'min_stock_threshold'])

function formatExpiresAt(value: string): string {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString('ru-RU')
}

function readField(config: PluginConfig | undefined, key: string): { value: string; masked: boolean } {
  const raw = config?.[key]
  if (raw === undefined || raw === null) return { value: '', masked: false }
  if (raw === MASK) return { value: '', masked: true }
  return { value: String(raw), masked: false }
}

/** Extra (unknown) config keys, with server-masked secrets dropped so they are never wiped. */
function extraConfigKeys(config: PluginConfig | undefined): PluginConfig {
  const extra: PluginConfig = {}
  if (!config) return extra
  for (const [key, value] of Object.entries(config)) {
    if (FLOAT_KEYS.has(key)) continue
    if (value === MASK) continue
    extra[key] = value
  }
  return extra
}

function Banner({ kind, text }: { kind: 'success' | 'error'; text: string }) {
  return (
    <div
      className={[
        'mt-4 rounded-md border px-3 py-2 text-sm',
        kind === 'success'
          ? 'border-emerald-200 bg-emerald-50 text-emerald-700'
          : 'border-red-200 bg-red-50 text-red-700',
      ].join(' ')}
    >
      {text}
    </div>
  )
}

function Toggle({
  enabled,
  disabled,
  busy,
  onChange,
}: {
  enabled: boolean
  disabled: boolean
  busy: boolean
  onChange: (next: boolean) => void
}) {
  return (
    <label
      className={[
        'inline-flex select-none items-center gap-2',
        disabled ? 'cursor-not-allowed opacity-60' : 'cursor-pointer',
      ].join(' ')}
    >
      <input
        type="checkbox"
        className="peer sr-only"
        checked={enabled}
        disabled={disabled}
        onChange={(e) => onChange(e.target.checked)}
      />
      <span className="relative h-6 w-11 flex-none rounded-full bg-slate-300 transition-colors after:absolute after:left-0.5 after:top-0.5 after:h-5 after:w-5 after:rounded-full after:bg-white after:shadow after:transition-transform after:content-[''] peer-checked:bg-emerald-500 peer-checked:after:translate-x-5 peer-focus-visible:ring-2 peer-focus-visible:ring-slate-900 peer-focus-visible:ring-offset-2" />
      <span className="text-sm font-medium text-slate-700">
        {busy ? 'Сохранение…' : enabled ? 'Вкл' : 'Выкл'}
      </span>
    </label>
  )
}

function TgNotifierForm({ plugin, onUpdated }: { plugin: Plugin; onUpdated: (p: Plugin) => void }) {
  const [botToken, setBotToken] = useState('')
  const [botTokenMasked, setBotTokenMasked] = useState(false)
  const [chatId, setChatId] = useState('')
  const [threshold, setThreshold] = useState('')
  const [saving, setSaving] = useState(false)
  const [banner, setBanner] = useState<{ kind: 'success' | 'error'; text: string } | null>(null)

  const configKey = useMemo(() => JSON.stringify(plugin.config ?? null), [plugin.config])

  useEffect(() => {
    const token = readField(plugin.config, 'bot_token')
    const chat = readField(plugin.config, 'chat_id')
    const min = readField(plugin.config, 'min_stock_threshold')
    setBotToken(token.value)
    setBotTokenMasked(token.masked)
    setChatId(chat.value)
    setThreshold(min.value)
    setBanner(null)
  }, [configKey, plugin.config])

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    setBanner(null)

    const config: PluginConfig = extraConfigKeys(plugin.config)
    const token = botToken.trim()
    const chat = chatId.trim()
    const min = threshold.trim()

    if (token !== '') config.bot_token = token
    if (chat !== '') config.chat_id = chat
    if (min !== '') {
      const parsed = Number(min)
      if (Number.isNaN(parsed)) {
        setBanner({ kind: 'error', text: 'Минимальный остаток должен быть числом' })
        return
      }
      config.min_stock_threshold = parsed
    }

    setSaving(true)
    try {
      const updated = await enablePlugin(TG_PLUGIN_CODE, { config })
      onUpdated(updated)
      setBanner({ kind: 'success', text: 'Настройки сохранены' })
    } catch (err) {
      setBanner({ kind: 'error', text: err instanceof Error ? err.message : 'Не удалось сохранить настройки' })
    } finally {
      setSaving(false)
    }
  }

  return (
    <form onSubmit={handleSubmit} className="mt-4 space-y-4 border-t border-slate-200 pt-4">
      <div className="grid gap-4 sm:grid-cols-2">
        <div className="sm:col-span-2">
          <label htmlFor={`${plugin.code}-bot_token`} className="mb-1 block text-sm font-medium text-slate-700">
            Токен бота
          </label>
          <input
            id={`${plugin.code}-bot_token`}
            type="password"
            autoComplete="off"
            value={botToken}
            onChange={(e) => setBotToken(e.target.value)}
            placeholder={botTokenMasked ? SECRET_PLACEHOLDER : '123456:ABC-DEF…'}
            className="w-full rounded-md border border-slate-300 px-3 py-2 text-sm outline-none transition focus:border-slate-900 focus:ring-1 focus:ring-slate-900"
          />
          {botTokenMasked ? (
            <p className="mt-1 text-xs text-slate-400">
              Токен уже сохранён. Оставьте поле пустым, чтобы не менять его.
            </p>
          ) : null}
        </div>

        <div>
          <label htmlFor={`${plugin.code}-chat_id`} className="mb-1 block text-sm font-medium text-slate-700">
            Chat ID
          </label>
          <input
            id={`${plugin.code}-chat_id`}
            type="text"
            value={chatId}
            onChange={(e) => setChatId(e.target.value)}
            placeholder="-1001234567890"
            className="w-full rounded-md border border-slate-300 px-3 py-2 text-sm outline-none transition focus:border-slate-900 focus:ring-1 focus:ring-slate-900"
          />
        </div>

        <div>
          <label
            htmlFor={`${plugin.code}-min_stock_threshold`}
            className="mb-1 block text-sm font-medium text-slate-700"
          >
            Минимальный остаток
          </label>
          <input
            id={`${plugin.code}-min_stock_threshold`}
            type="number"
            value={threshold}
            onChange={(e) => setThreshold(e.target.value)}
            placeholder="5"
            className="w-full rounded-md border border-slate-300 px-3 py-2 text-sm outline-none transition focus:border-slate-900 focus:ring-1 focus:ring-slate-900"
          />
        </div>
      </div>

      <button
        type="submit"
        disabled={saving}
        className="rounded-md bg-slate-900 px-4 py-2 text-sm font-medium text-white transition-colors hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-60"
      >
        {saving ? 'Сохранение…' : 'Сохранить настройки'}
      </button>

      {banner ? <Banner kind={banner.kind} text={banner.text} /> : null}
    </form>
  )
}

function GenericConfigForm({ plugin, onUpdated }: { plugin: Plugin; onUpdated: (p: Plugin) => void }) {
  const [text, setText] = useState(() => JSON.stringify(plugin.config ?? {}, null, 2))
  const [saving, setSaving] = useState(false)
  const [banner, setBanner] = useState<{ kind: 'success' | 'error'; text: string } | null>(null)

  const configKey = useMemo(() => JSON.stringify(plugin.config ?? null), [plugin.config])
  const hasMasked = useMemo(() => {
    const config = plugin.config
    if (!config) return false
    return Object.values(config).some((value) => value === MASK)
  }, [plugin.config])

  useEffect(() => {
    setText(JSON.stringify(plugin.config ?? {}, null, 2))
    setBanner(null)
  }, [configKey, plugin.config])

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    setBanner(null)

    let parsed: unknown
    try {
      parsed = JSON.parse(text)
    } catch {
      setBanner({ kind: 'error', text: 'Некорректный JSON' })
      return
    }

    if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
      setBanner({ kind: 'error', text: 'Конфигурация должна быть JSON-объектом' })
      return
    }

    const config: PluginConfig = {}
    for (const [key, value] of Object.entries(parsed as PluginConfig)) {
      if (value === MASK) continue
      config[key] = value
    }

    setSaving(true)
    try {
      const updated = await enablePlugin(plugin.code, { config })
      onUpdated(updated)
      setBanner({ kind: 'success', text: 'Настройки сохранены' })
    } catch (err) {
      setBanner({ kind: 'error', text: err instanceof Error ? err.message : 'Не удалось сохранить настройки' })
    } finally {
      setSaving(false)
    }
  }

  return (
    <form onSubmit={handleSubmit} className="mt-4 space-y-3 border-t border-slate-200 pt-4">
      <div>
        <label htmlFor={`${plugin.code}-config`} className="mb-1 block text-sm font-medium text-slate-700">
          Конфигурация (JSON)
        </label>
        <textarea
          id={`${plugin.code}-config`}
          rows={6}
          spellCheck={false}
          value={text}
          onChange={(e) => setText(e.target.value)}
          className="w-full rounded-md border border-slate-300 px-3 py-2 font-mono text-xs outline-none transition focus:border-slate-900 focus:ring-1 focus:ring-slate-900"
        />
        {hasMasked ? (
          <p className="mt-1 text-xs text-slate-400">
            Секретные поля со значением «{MASK}» уже сохранены на сервере и не будут изменены.
          </p>
        ) : null}
      </div>

      <button
        type="submit"
        disabled={saving}
        className="rounded-md bg-slate-900 px-4 py-2 text-sm font-medium text-white transition-colors hover:bg-slate-800 disabled:cursor-not-allowed disabled:opacity-60"
      >
        {saving ? 'Сохранение…' : 'Сохранить настройки'}
      </button>

      {banner ? <Banner kind={banner.kind} text={banner.text} /> : null}
    </form>
  )
}

function PluginCard({ plugin, onUpdated }: { plugin: Plugin; onUpdated: (p: Plugin) => void }) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const handleToggle = async (next: boolean) => {
    setError(null)
    setBusy(true)
    try {
      const updated = next ? await enablePlugin(plugin.code, {}) : await disablePlugin(plugin.code)
      onUpdated(updated)
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Не удалось изменить состояние плагина')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="rounded-xl border border-slate-200 bg-white p-5 shadow-sm">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="text-base font-semibold text-slate-900">{plugin.name}</h2>
            <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 text-xs font-medium text-slate-500">
              v{plugin.version}
            </span>
            <span className="rounded-full border border-slate-200 bg-slate-50 px-2 py-0.5 font-mono text-xs text-slate-500">
              {plugin.code}
            </span>
          </div>
          {plugin.description ? (
            <p className="mt-1 text-sm text-slate-500">{plugin.description}</p>
          ) : null}
          {plugin.expires_at ? (
            <p className="mt-1 text-xs text-slate-400">Действует до: {formatExpiresAt(plugin.expires_at)}</p>
          ) : null}
        </div>

        <Toggle
          enabled={plugin.enabled}
          disabled={busy || !plugin.registered}
          busy={busy}
          onChange={(next) => void handleToggle(next)}
        />
      </div>

      {!plugin.registered ? (
        <p className="mt-3 rounded-md border border-amber-200 bg-amber-50 px-3 py-2 text-sm text-amber-800">
          Плагин не входит в текущую сборку
        </p>
      ) : null}

      {error ? <Banner kind="error" text={error} /> : null}

      {plugin.registered && plugin.enabled ? (
        plugin.code === TG_PLUGIN_CODE ? (
          <TgNotifierForm plugin={plugin} onUpdated={onUpdated} />
        ) : (
          <GenericConfigForm plugin={plugin} onUpdated={onUpdated} />
        )
      ) : null}
    </div>
  )
}

export default function PluginsPage() {
  const [plugins, setPlugins] = useState<Plugin[]>([])
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)

  const load = async () => {
    setLoading(true)
    setLoadError(null)
    try {
      const res = await listPlugins()
      setPlugins(res.plugins ?? [])
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : 'Не удалось загрузить плагины')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
  }, [])

  const handleUpdated = (updated: Plugin) => {
    setPlugins((prev) => prev.map((item) => (item.code === updated.code ? { ...item, ...updated } : item)))
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight text-slate-900">Плагины</h1>
          <p className="mt-1 text-sm text-slate-500">Подключите и настройте дополнительные возможности.</p>
        </div>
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
      ) : plugins.length === 0 ? (
        <div className="rounded-xl border border-dashed border-slate-300 bg-white p-10 text-center">
          <p className="text-sm font-medium text-slate-700">Плагины не найдены</p>
          <p className="mt-1 text-sm text-slate-500">В текущей сборке нет доступных плагинов.</p>
        </div>
      ) : (
        <div className="space-y-4">
          {plugins.map((plugin) => (
            <PluginCard key={plugin.code} plugin={plugin} onUpdated={handleUpdated} />
          ))}
        </div>
      )}
    </div>
  )
}
