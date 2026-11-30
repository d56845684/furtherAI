// High-risk tool confirmation (docs/02-api.md §6). The user — never the LLM —
// approves. args shown here are the user's own pending parameters.
import { TriangleAlert } from 'lucide-react'

export type Confirmation = {
  nonce: string
  tool: string
  args: Record<string, unknown>
  summary?: string
  expires_at?: string
  decided?: 'approve' | 'reject'
}

export default function ConfirmCard({ c, onDecide }: { c: Confirmation; onDecide: (nonce: string, d: 'approve' | 'reject', tool: string) => void }) {
  const expired = c.expires_at ? new Date(c.expires_at).getTime() < Date.now() : false
  return (
    <div className="confirm">
      <div className="title">
        <TriangleAlert size={16} />
        需要你的確認：{c.tool}
      </div>
      {c.summary && <p>{c.summary}</p>}
      <table>
        <tbody>
          {Object.entries(c.args ?? {}).map(([k, v]) => (
            <tr key={k}>
              <th>{k}</th>
              <td>{typeof v === 'string' ? v : JSON.stringify(v)}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {c.decided ? (
        <p className="decided">{c.decided === 'approve' ? '已確認執行' : '已拒絕'}</p>
      ) : expired ? (
        <p className="decided">已過期，請重新發起</p>
      ) : (
        <div className="actions">
          <button className="btn" onClick={() => onDecide(c.nonce, 'reject', c.tool)}>
            拒絕
          </button>
          <button className="btn danger" onClick={() => onDecide(c.nonce, 'approve', c.tool)}>
            確認執行
          </button>
        </div>
      )}
      {c.expires_at && !c.decided && <small>有效至 {new Date(c.expires_at).toLocaleTimeString()}</small>}
    </div>
  )
}
