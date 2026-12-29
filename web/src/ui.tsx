import { useEffect, useState, type ReactNode } from 'react'
import { Badge as MBadge, Button, Checkbox, Group, Modal, Pill, ScrollArea, Stack, Text, TextInput, Textarea } from '@mantine/core'

// Shared UI kit on top of Mantine. dialog.form() is the one way to ask the
// user for input (admin writes always go through it with withReason, so the
// audit reason cannot be skipped); confirm()/prompt() are shortcuts. Mount
// <DialogHost/> once at the root.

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
  secret?: boolean // masked while typing (connection strings)
  // options turns the field into a checkbox list; value is the comma-joined
  // selection. allowOther adds a free-text box for values not in the list.
  options?: { value: string; label?: string; hint?: string }[]
  allowOther?: boolean
  single?: boolean // options only: ticking one unticks the rest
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

const fieldsOf = (p: FormSpec): Field[] => (p.withReason ? [...p.fields, reasonField] : p.fields)

export function DialogHost() {
  const [p, setP] = useState<Pending | null>(null)
  const [values, setValues] = useState<Record<string, string>>({})
  const [touched, setTouched] = useState(false)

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

  const fields = p ? fieldsOf(p) : []
  const invalid = (f: Field) => {
    const v = (values[f.name] ?? '').trim()
    if (f.required && !v) return '必填'
    if (v && f.pattern && !f.pattern.test(v)) return f.hint ? `格式不符：${f.hint}` : '格式不符'
    return null
  }
  const problems = fields.map(invalid)
  const ok = problems.every((x) => x === null)
  const finish = (v: Record<string, string> | null) => {
    if (!p) return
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
    <Modal opened={!!p} onClose={() => finish(null)} title={p?.title} size="md">
      {p && (
        <form
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) submit()
          }}
        >
          <Stack gap="sm">
            {p.body && (
              <Text size="sm" c="dimmed" component="div">
                {p.body}
              </Text>
            )}
            {fields.map((f, i) => {
              const err = touched ? problems[i] : null
              const set = (v: string) => setValues({ ...values, [f.name]: v })
              if (f.options)
                return (
                  <Stack key={f.name} gap={4}>
                    <Text size="sm" fw={500}>
                      {f.label}
                      {f.required && (
                        <Text span c="red">
                          {' '}
                          *
                        </Text>
                      )}
                    </Text>
                    <Choices field={f} value={values[f.name] ?? ''} onChange={set} />
                    {err ? (
                      <Text size="xs" c="red">
                        {err}
                      </Text>
                    ) : (
                      f.hint && (
                        <Text size="xs" c="dimmed">
                          {f.hint}
                        </Text>
                      )
                    )}
                  </Stack>
                )
              const common = {
                key: f.name,
                label: f.label,
                required: f.required,
                placeholder: f.placeholder,
                description: err ? undefined : f.hint,
                error: err,
                value: values[f.name] ?? '',
                autoFocus: f.autoFocus ?? i === 0,
                'data-autofocus': (f.autoFocus ?? i === 0) ? true : undefined,
              }
              return f.multiline ? (
                <Textarea {...common} autosize minRows={2} onChange={(e) => set(e.currentTarget.value)} />
              ) : (
                <TextInput
                  {...common}
                  type={f.secret ? 'password' : undefined}
                  autoComplete={f.secret ? 'off' : undefined}
                  onChange={(e) => set(e.currentTarget.value)}
                />
              )
            })}
            <Group justify="flex-end" mt="xs">
              <Button variant="default" onClick={() => finish(null)}>
                取消
              </Button>
              <Button type="submit" color={p.danger ? 'red' : undefined} disabled={touched && !ok}>
                {p.confirmText ?? (p.danger ? '刪除' : '確定')}
              </Button>
            </Group>
          </Stack>
        </form>
      )}
    </Modal>
  )
}

// Checkbox list; selected values not in options (from allowOther or stale
// data) are shown as removable pills so nothing silently disappears.
function Choices({ field, value, onChange }: { field: Field; value: string; onChange: (v: string) => void }) {
  const [other, setOther] = useState('')
  const selected = split(value)
  const known = new Set((field.options ?? []).map((o) => o.value))
  const extra = selected.filter((v) => !known.has(v))
  const toggle = (v: string, on: boolean) =>
    field.single ? onChange(on ? v : '') : onChange((on ? [...selected.filter((x) => x !== v), v] : selected.filter((x) => x !== v)).join(', '))
  const addOther = () => {
    const vs = split(other).filter((v) => !selected.includes(v))
    if (vs.length) onChange([...selected, ...vs].join(', '))
    setOther('')
  }
  return (
    <Stack gap="xs">
      <ScrollArea.Autosize mah={260} type="auto" className="choices">
        <Stack gap={2}>
          {(field.options ?? []).length === 0 && (
            <Text size="sm" c="dimmed">
              （沒有可選項目）
            </Text>
          )}
          {(field.options ?? []).map((o) => (
            <Checkbox
              key={o.value}
              className={'choice' + (selected.includes(o.value) ? ' on' : '')}
              checked={selected.includes(o.value)}
              onChange={(e) => toggle(o.value, e.currentTarget.checked)}
              label={
                <Group justify="space-between" gap="xs" wrap="nowrap">
                  <span>{o.label ?? o.value}</span>
                  {o.hint && (
                    <Text size="xs" c="dimmed" span>
                      {o.hint}
                    </Text>
                  )}
                </Group>
              }
              styles={{ labelWrapper: { flex: 1 } }}
            />
          ))}
        </Stack>
      </ScrollArea.Autosize>
      {extra.length > 0 && (
        <Pill.Group>
          {extra.map((v) => (
            <Pill key={v} withRemoveButton onRemove={() => toggle(v, false)}>
              {v}
            </Pill>
          ))}
        </Pill.Group>
      )}
      {field.allowOther && (
        <Group gap="xs">
          <TextInput
            style={{ flex: 1 }}
            size="sm"
            placeholder="其他（逗號分隔）"
            value={other}
            onChange={(e) => setOther(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault()
                addOther()
              }
            }}
          />
          <Button size="sm" variant="default" onClick={addOther} disabled={!other.trim()}>
            加入
          </Button>
        </Group>
      )}
    </Stack>
  )
}

// Status badge used by tool rows, admin tables and audit outcomes.
const tones = { ok: 'teal', bad: 'red', warn: 'orange', muted: 'gray', info: 'blue' } as const
// P17 文件分級：誰能讀由 ACL 決定，分級決定內容能不能送給模型
export const classification = {
  public: { label: '公開', tone: 'muted', hint: '內容照送模型' },
  internal: { label: '內部', tone: 'info', hint: '內容照送模型；身分證、卡號遮罩' },
  confidential: { label: '機密', tone: 'warn', hint: '另遮罩手機、Email' },
  restricted: { label: '限閱', tone: 'bad', hint: '內容不送模型，只給標題與連結' },
} as const satisfies Record<string, { label: string; tone: keyof typeof tones; hint: string }>
export function Badge({ tone, children }: { tone: keyof typeof tones; children: ReactNode }) {
  return <MBadge color={tones[tone]}>{children}</MBadge>
}
