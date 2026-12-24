"use client"

import { EyeIcon, RotateCcwIcon } from "lucide-react"
import { useEffect, useState } from "react"

import { Field } from "@/components/common"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { SegmentedTabs } from "@/components/ui/segmented-tabs"
import { Textarea } from "@/components/ui/textarea"
import { api } from "@/lib/api"
import type { AgentSettings, Brand, PromptSections } from "@/lib/types"
import { useDelayedPending } from "@/lib/use-delayed-pending"

const sections = {
  identity: { label: "身份与人设", hint: "用 {brand} 引用品牌名称。品牌简介会自动附在身份之后。" },
  scope: { label: "业务范围", hint: "说明可以解答的问题，以及遇到无关话题时如何回应。" },
  strategy: { label: "回答策略", hint: "设置如何澄清问题和追问细节。图片、脱敏、工具调用与转人工规则由系统保留。" },
  style: { label: "回复风格", hint: "设置回答的语气与组织方式。排版由下方 Markdown 开关控制。" },
  extraPrompt: { label: "业务口径补充", hint: "追加到提示词末尾，适合填写价格规则、禁止承诺的事项或常用话术。" },
}

type Section = keyof typeof sections
const keys = Object.keys(sections) as Section[]

interface Props {
  agent: AgentSettings
  brand: Brand
  catalogEnabled: boolean
  onChange: (agent: AgentSettings) => void
}

export function PromptEditor({ agent, brand, catalogEnabled, onChange }: Props) {
  const [active, setActive] = useState<Section>("identity")
  const [defaults, setDefaults] = useState<{ markdown: boolean; text: PromptSections }>()
  const [preview, setPreview] = useState("")
  const { pending, track } = useDelayedPending()

  useEffect(() => {
    let ignore = false
    api.get<PromptSections>(`/api/settings/prompt-defaults?markdown=${agent.replyMarkdown}`)
      .then((data) => { if (!ignore) setDefaults({ markdown: agent.replyMarkdown, text: data }) })
      .catch(() => {})
    return () => { ignore = true }
  }, [agent.replyMarkdown])

  const values = { ...agent.prompt, extraPrompt: agent.extraPrompt }
  const current = values[active]
  const fallback = active !== "extraPrompt" && defaults?.markdown === agent.replyMarkdown ? defaults.text[active] : ""
  const update = (text: string) => {
    if (active === "extraPrompt") onChange({ ...agent, extraPrompt: text })
    else onChange({ ...agent, prompt: { ...agent.prompt, [active]: text } })
  }
  const showPreview = () =>
    track(async () => {
      const data = await api.post<{ prompt: string }>("/api/settings/prompt-preview", { brand, agent, catalogEnabled })
      setPreview(data.prompt)
    }).catch(() => {})

  return (
    <section className="grid min-w-0 gap-3 border-b pb-5" aria-label="系统提示词">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="font-medium">系统提示词</h3>
        <Button type="button" variant="outline" size="sm" onClick={showPreview} disabled={pending}>
          <EyeIcon />{pending ? "生成中…" : "预览完整提示词"}
        </Button>
      </div>
      <SegmentedTabs
        className="max-w-full"
        items={keys.map((key) => ({ key, label: sections[key].label, dot: !!values[key]?.trim() }))}
        value={active}
        onChange={setActive}
      />
      <Field htmlFor="prompt-section" label={sections[active].label} hint={sections[active].hint}>
        <Textarea
          key={active}
          id="prompt-section"
          className="min-h-32 max-h-80 leading-relaxed"
          value={current ?? ""}
          placeholder={active === "extraPrompt" ? "例如：退款统一引导用户提交工单，不承诺到账时间。" : fallback}
          onChange={(event) => update(event.target.value)}
        />
      </Field>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="text-xs text-muted-foreground">蓝点表示已自定义。留空使用默认值，保存设置后生效。</span>
        <div className="flex gap-1">
          {fallback && !current && (
            <Button type="button" size="sm" variant="ghost" onClick={() => update(fallback)}>编辑默认文案</Button>
          )}
          <Button type="button" size="sm" variant="ghost" disabled={!current} onClick={() => update("")}>
            <RotateCcwIcon />恢复本区默认
          </Button>
        </div>
      </div>
      <Dialog open={!!preview} onOpenChange={(open) => { if (!open) setPreview("") }}>
        <DialogContent className="sm:max-w-3xl">
          <DialogHeader>
            <DialogTitle>完整系统提示词</DialogTitle>
            <DialogDescription>按当前草稿和启用的技能生成，包含固定规则。预览不会保存设置或调用模型。</DialogDescription>
          </DialogHeader>
          <pre className="min-w-0 rounded-lg bg-muted/50 p-4 font-sans text-sm leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere]">{preview}</pre>
        </DialogContent>
      </Dialog>
    </section>
  )
}
