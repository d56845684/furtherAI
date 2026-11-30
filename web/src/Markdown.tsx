import { useMemo } from 'react'
import DOMPurify from 'dompurify'
import { marked } from 'marked'

// Assistant answers are markdown (Gemini). Rendered via marked, sanitised by
// DOMPurify (model output is untrusted), links forced to new tabs.
marked.setOptions({ gfm: true, breaks: true })
DOMPurify.addHook('afterSanitizeAttributes', (node) => {
  if (node.tagName === 'A') {
    node.setAttribute('target', '_blank')
    node.setAttribute('rel', 'noopener noreferrer')
  }
})

export default function Markdown({ text }: { text: string }) {
  const html = useMemo(() => DOMPurify.sanitize(marked.parse(text, { async: false }) as string), [text])
  return <div className="md" dangerouslySetInnerHTML={{ __html: html }} />
}
