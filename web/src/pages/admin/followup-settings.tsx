import { useMutation } from "@tanstack/react-query"
import { Send, Users } from "lucide-react"
import { useState } from "react"
import { showToast } from "@/components/toast"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { type TranslationKeys, useI18n } from "@/i18n"
import { admin } from "@/lib/api"

// Follow-up emails (server: model.AutoFollowupKinds). Each automatic one
// is OFF until switched on here; only "true" turns it on.
export const FOLLOWUP_KINDS = [
  "followup_not_installed",
  "followup_went_quiet",
  "followup_invite_pending",
  "news_upgrade",
  "news_winback",
  "news_release",
] as const
type FollowupKind = (typeof FOLLOWUP_KINDS)[number]

// The kinds with a days setting, and their server defaults.
const DAYS_DEFAULTS: Partial<Record<FollowupKind, string>> = {
  followup_not_installed: "10,3",
  followup_went_quiet: "14",
  followup_invite_pending: "5",
  news_upgrade: "30",
  news_winback: "30",
}

export const FOLLOWUP_KEYS = [
  "email_followup_followup_not_installed",
  "email_followup_followup_went_quiet",
  "email_followup_followup_invite_pending",
  "email_followup_news_upgrade",
  "email_followup_news_winback",
  "email_followup_news_release",
  "email_followup_followup_not_installed_days",
  "email_followup_followup_went_quiet_days",
  "email_followup_followup_invite_pending_days",
  "email_followup_news_upgrade_days",
  "email_followup_news_winback_days",
  "email_followup_news_audience",
  "email_followup_news_per_run",
  "customer_email_notice",
] as const
export type FollowupKey = (typeof FOLLOWUP_KEYS)[number]

// What an unset key means, so the form reads clean when untouched.
export const FOLLOWUP_DEFAULTS: Partial<Record<FollowupKey, string>> = {
  ...Object.fromEntries(FOLLOWUP_KINDS.map((k) => [`email_followup_${k}`, "false"])),
  ...Object.fromEntries(Object.entries(DAYS_DEFAULTS).map(([k, v]) => [`email_followup_${k}_days`, v])),
  email_followup_news_audience: "consented",
  email_followup_news_per_run: "500",
}

const NOTICE_MAX = 1200

export function FollowupEmailsCard({
  form,
  set,
  dirty,
}: {
  form: Record<string, string>
  set: (key: FollowupKey, value: string) => void
  dirty: boolean
}) {
  const { t } = useI18n()
  const val = (k: FollowupKey) => form[k] || FOLLOWUP_DEFAULTS[k] || ""
  const [reach, setReach] = useState<Record<string, { total: number; sample: string[] }>>({})

  const reachMut = useMutation({
    mutationFn: (kind: string) => admin.followupReach(kind),
    onSuccess: (r) => setReach((prev) => ({ ...prev, [r.kind]: r })),
    onError: (e) => showToast(e instanceof Error ? e.message : String(e), "error"),
  })
  const testMut = useMutation({
    mutationFn: (kind: string) => admin.sendFollowupTest(kind),
    onSuccess: (r) => showToast(t("followups.testSent", { email: r.to }), "success"),
    onError: (e) => showToast(e instanceof Error ? e.message : String(e), "error"),
  })
  const notice = form.customer_email_notice || ""

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">{t("followups.settingsTitle")}</CardTitle>
        <p className="text-sm text-muted-foreground">{t("followups.settingsDesc")}</p>
      </CardHeader>
      <CardContent className="space-y-6">
        {(["reminders", "news"] as const).map((group) => (
          <fieldset key={group} className="space-y-3">
            <legend className="mb-1 text-sm font-medium">{t(`followups.group.${group}` as TranslationKeys)}</legend>
            {FOLLOWUP_KINDS.filter((k) => (group === "news") === k.startsWith("news_")).map((kind) => {
              const key = `email_followup_${kind}` as FollowupKey
              const daysKey = `email_followup_${kind}_days` as FollowupKey
              const on = form[key] === "true"
              const r = reach[kind]
              return (
                <div key={kind} className="space-y-1.5 border-b pb-3 last:border-0">
                  <div className="flex flex-wrap items-center gap-3">
                    <input
                      type="checkbox"
                      id={key}
                      checked={on}
                      onChange={(e) => set(key, e.target.checked ? "true" : "false")}
                      className="h-4 w-4 rounded border-input accent-primary"
                    />
                    <Label htmlFor={key} className="font-normal flex-1 min-w-48">
                      {t(`followups.kind.${kind}` as TranslationKeys)}
                    </Label>
                    {kind in DAYS_DEFAULTS && (
                      <span className="flex items-center gap-1 text-xs text-muted-foreground">
                        {t(`followups.daysLabel.${kind}` as TranslationKeys)}
                        <Input
                          className="h-7 w-20 text-xs"
                          value={val(daysKey)}
                          onChange={(e) => set(daysKey, e.target.value)}
                        />
                      </span>
                    )}
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={reachMut.isPending || dirty}
                      onClick={() => reachMut.mutate(kind)}
                      title={t("followups.reachHint")}
                    >
                      <Users className="h-3.5 w-3.5 mr-1" /> {t("followups.reach")}
                    </Button>
                    <Button size="sm" variant="ghost" disabled={testMut.isPending} onClick={() => testMut.mutate(kind)}>
                      <Send className="h-3.5 w-3.5 mr-1" /> {t("followups.sendTest")}
                    </Button>
                  </div>
                  <p className="ml-7 text-xs text-muted-foreground">{t(`followups.when.${kind}` as TranslationKeys)}</p>
                  {r && (
                    <p className="ml-7 text-xs">
                      {t("followups.reachResult", { count: r.total })}
                      {r.sample.length > 0 && <span className="text-muted-foreground"> · {r.sample.join(", ")}</span>}
                    </p>
                  )}
                </div>
              )
            })}
          </fieldset>
        ))}

        <div className="grid gap-4 sm:grid-cols-2">
          <div className="space-y-1.5">
            <Label>{t("followups.audience")}</Label>
            <Select
              value={val("email_followup_news_audience")}
              onValueChange={(v) => set("email_followup_news_audience", v)}
            >
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="consented">{t("followups.audience.consented")}</SelectItem>
                <SelectItem value="customers">{t("followups.audience.customers")}</SelectItem>
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">{t("followups.audienceHint")}</p>
          </div>
          <div className="space-y-1.5">
            <Label>{t("followups.perRun")}</Label>
            <Input
              className="w-32"
              value={val("email_followup_news_per_run")}
              onChange={(e) => set("email_followup_news_per_run", e.target.value)}
            />
            <p className="text-xs text-muted-foreground">{t("followups.perRunHint")}</p>
          </div>
        </div>

        <div className="space-y-1.5">
          <Label htmlFor="customer_email_notice">{t("followups.notice")}</Label>
          <textarea
            id="customer_email_notice"
            className="w-full min-h-20 rounded-md border border-input bg-background px-3 py-2 text-sm"
            maxLength={NOTICE_MAX}
            value={notice}
            placeholder={t("followups.noticePlaceholder")}
            onChange={(e) => set("customer_email_notice", e.target.value)}
          />
          <p className="text-xs text-muted-foreground">
            {t("followups.noticeHint")} ({notice.length}/{NOTICE_MAX})
          </p>
        </div>
      </CardContent>
    </Card>
  )
}
