import { useEffect, useRef, useState, type ReactNode } from 'react'
import { Check, ChevronDown, X } from 'lucide-react'

// Shared UI kit: one in-app <dialog> replaces window.confirm/prompt (which
// render as un-styleable native sheets). dialog.form() is the primitive;
// confirm()/prompt() are shortcuts. Mount <DialogHost/> once at the root.

export type Field = {
  name: string
  label: string
  defaultValue?: string
  placeholder?: string
  hint?: string
  multiline?: boolean
  required?: boolean
  pattern?: RegExp
  autoFocus?: boolean
  // options turns the field into a checkbox list; value is the comma-joined
  // selection. allowOther adds a free-text box for values not in the list.
  options?: { value: string; label?: string; hint?: string }[]
  allowOther?: boolean
}

const split = (s: string) =>
  s
    .split(/[,\s]+/)
    .map((x) => x.trim())
    .filter(Boolean)

type FormSpec = {
  title: string
  body?: ReactNode
  fields: Field[]
  confirmText?: string
  danger?: boolean
  // withReason appends the mandatory audit reason field (admin writes)
  withReason?: boolean
}

type Pending = FormSpec & { resolve: (v: Record<string, string> | null) => void }

let setPendingRef: ((p: Pending | null) => void) | null = null
const queue: Pending[] = []

function show(spec: FormSpec): Promise<Record<string, string> | null> {
  return new Promise((resolve) => {
    const p = { ...spec, resolve }
    if (setPendingRef) setPendingRef(p)
    else queue.push(p)
  })
}

export const reasonField: Field = { name: 'reason', label: '變更理由', placeholder: '會寫進稽核紀錄，例如：OPS-1234 部門重組', required: true, multiline: true }

export const dialog = {
  form: show,
  confirm: async (title: string, body?: ReactNode, opts: { confirmText?: string; danger?: boolean } = {}) =>
    (await show({ title, body, fields: [], ...opts })) !== null,
  prompt: async (title: string, field: Omit<Field, 'name'>, opts: { body?: ReactNode; confirmText?: string } = {}) => {
    const r = await show({ title, fields: [{ name: 'value', autoFocus: true, ...field }], ...opts })
    return r ? r.value : null
  },
}

export function DialogHost() {
  const [p, setP] = useState<Pending | null>(null)
  const [values, setValues] = useState<Record<string, string>>({})
  const [touched, setTouched] = useState(false)
  const ref = useRef<HTMLDialogElement>(null)

  useEffect(() => {
    setPendingRef = (next) => {
      setP(next)
      setTouched(false)
      setValues(Object.fromEntries((next ? fieldsOf(next) : []).map((f) => [f.name, f.defaultValue ?? ''])))
    }
    if (queue.length) setPendingRef(queue.shift()!)
    return () => {
      setPendingRef = null
    }
  }, [])
  useEffect(() => {
    const el = ref.current
    if (!el) return
    if (p && !el.open) el.showModal()
    if (!p && el.open) el.close()
  }, [p])

  if (!p) return <dialog ref={ref} className="dlg" />
  const fields = fieldsOf(p)
  const invalid = (f: Field) => {
    const v = (values[f.name] ?? '').trim()
    if (f.required && !v) return '必填'
    if (v && f.pattern && !f.pattern.test(v)) return '格式不符'
    return null
  }
  const problems = fields.map(invalid)
  const ok = problems.every((x) => x === null)
  const finish = (v: Record<string, string> | null) => {
    const resolve = p.resolve
    setP(null)
    resolve(v)
  }
  const submit = () => {
    setTouched(true)
    if (!ok) return
    finish(Object.fromEntries(fields.map((f) => [f.name, (values[f.name] ?? '').trim()])))
  }
  return (
    <dialog
      ref={ref}
      className="dlg"
      onCancel={(e) => {
        e.preventDefault()
        finish(null)
      }}
      onClick={(e) => {
        if (e.target === ref.current) finish(null) // backdrop
      }}
    >
      <form
        method="dialog"
        className="dlg-card"
        onSubmit={(e) => {
          e.preventDefault()
          submit()
        }}
        onKeyDown={(e) => {
          if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) submit()
        }}
      >
        <h2>{p.title}</h2>
        <button type="button" className="btn icon dlg-close" onClick={() => finish(null)} aria-label="關閉">
          <X size={18} />
        </button>
        {p.body && <div className="dlg-body">{p.body}</div>}
        {fields.map((f, i) => (
          <label key={f.name} className="field">
            <span>
              {f.label}
              {f.required && <em> *</em>}
            </span>
            {f.options ? (
              <Choices field={f} value={values[f.name] ?? ''} onChange={(v) => setValues({ ...values, [f.name]: v })} />
            ) : f.multiline ? (
              <textarea
                className="input"
                rows={3}
                autoFocus={f.autoFocus ?? i === 0}
                placeholder={f.placeholder}
                value={values[f.name] ?? ''}
                onChange={(e) => setValues({ ...values, [f.name]: e.target.value })}
              />
            ) : (
              <input
                className="input"
                autoFocus={f.autoFocus ?? i === 0}
                placeholder={f.placeholder}
                value={values[f.name] ?? ''}
                onChange={(e) => setValues({ ...values, [f.name]: e.target.value })}
              />
            )}
            {touched && problems[i] ? <small className="bad">{problems[i]}</small> : f.hint ? <small>{f.hint}</small> : null}
          </label>
        ))}
        <div className="dlg-actions">
          <button type="button" className="btn" onClick={() => finish(null)}>
            取消
          </button>
          <button type="submit" className={'btn ' + (p.danger ? 'danger' : 'primary')} disabled={touched && !ok}>
            {p.confirmText ?? (p.danger ? '刪除' : '確定')}
          </button>
        </div>
      </form>
    </dialog>
  )
}

// Checkbox list; selected values not in options (from allowOther or stale
// data) are shown as removable chips so nothing silently disappears.
function Choices({ field, value, onChange }: { field: Field; value: string; onChange: (v: string) => void }) {
  const [other, setOther] = useState('')
  const selected = split(value)
  const known = new Set((field.options ?? []).map((o) => o.value))
  const extra = selected.filter((v) => !known.has(v))
  const toggle = (v: string, on: boolean) => onChange((on ? [...selected.filter((x) => x !== v), v] : selected.filter((x) => x !== v)).join(', '))
  const addOther = () => {
    const vs = split(other).filter((v) => !selected.includes(v))
    if (vs.length) onChange([...selected, ...vs].join(', '))
    setOther('')
  }
  return (
    <div className="choices">
      {(field.options ?? []).length === 0 && <small className="muted">（沒有可選項目）</small>}
      {(field.options ?? []).map((o) => (
        <label key={o.value} className={'choice' + (selected.includes(o.value) ? ' on' : '')}>
          <input type="checkbox" checked={selected.includes(o.value)} onChange={(e) => toggle(o.value, e.target.checked)} />
          <span>{o.label ?? o.value}</span>
          {o.hint && <small>{o.hint}</small>}
        </label>
      ))}
      {extra.length > 0 && (
        <div className="chips left">
          {extra.map((v) => (
            <button key={v} type="button" className="chip on" title="移除" onClick={() => toggle(v, false)}>
              {v} ×
            </button>
          ))}
        </div>
      )}
      {field.allowOther && (
        <div className="row">
          <input
            className="input grow"
            placeholder="其他（逗號分隔）"
            value={other}
            onChange={(e) => setOther(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault()
                addOther()
              }
            }}
          />
          <button type="button" className="btn small" onClick={addOther} disabled={!other.trim()}>
            加入
          </button>
        </div>
      )}
    </div>
  )
}

function fieldsOf(p: FormSpec): Field[] {
  return p.withReason ? [...p.fields, reasonField] : p.fields
}

// Status badge used by tool rows, admin tables and audit outcomes.
export function Badge({ tone, children }: { tone: 'ok' | 'bad' | 'warn' | 'muted' | 'info'; children: ReactNode }) {
  return <span className={'badge ' + tone}>{children}</span>
}

// Dropdown: a styled replacement for <select>. Options may carry a depth for
// tree-shaped lists and a hint shown on the right. Closes on outside click / Esc.
export type DropdownOption = { value: string; label: string; depth?: number; hint?: string }
export function Dropdown({
  value,
  options,
  onChange,
  placeholder = '選擇',
  title,
}: {
  value: string
  options: DropdownOption[]
  onChange: (v: string) => void
  placeholder?: string
  title?: string
}) {
  const [open, setOpen] = useState(false)
  const ref = useRef<HTMLDivElement>(null)
  useEffect(() => {
    if (!open) return
    const onDoc = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setOpen(false)
    }
    document.addEventListener('mousedown', onDoc)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onDoc)
      document.removeEventListener('keydown', onKey)
    }
  }, [open])
  const current = options.find((o) => o.value === value)
  return (
    <div className={'dropdown' + (open ? ' open' : '')} ref={ref}>
      <button type="button" className="btn dropdown-btn" onClick={() => setOpen(!open)} title={title} aria-haspopup="listbox" aria-expanded={open}>
        <span className="grow">{current?.label ?? placeholder}</span>
        <ChevronDown size={14} />
      </button>
      {open && (
        <div className="menu" role="listbox">
          {options.map((o) => (
            <button
              key={o.value}
              type="button"
              role="option"
              aria-selected={o.value === value}
              className={'item' + (o.value === value ? ' on' : '')}
              style={{ paddingLeft: 12 + (o.depth ?? 0) * 16 }}
              onClick={() => {
                onChange(o.value)
                setOpen(false)
              }}
            >
              <span className="grow">{o.label}</span>
              {o.hint && <small>{o.hint}</small>}
              {o.value === value && <Check size={14} />}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}
