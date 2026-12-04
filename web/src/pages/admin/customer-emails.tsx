import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Send } from "lucide-react"
import { useState } from "react"
import { showToast } from "@/components/toast"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { type TranslationKeys, useI18n } from "@/i18n"
import { admin, type CustomerEmails, errorCode, type FollowupOption } from "@/lib/api"
import { formatDate } from "@/lib/utils"

type LicenseRow = CustomerEmails["licenses"][number]

// The customer's Emails tab: for each licence, a Send button per
// follow-up email (greyed out with the reason when it doesn't apply),
// the customer's choices, and every follow-up they got.
export default function CustomerEmailsTab({ userId }: { userId: string }) {
  const { t } = useI18n()
  const qc = useQueryClient()
  const { data, isLoading } = useQuery({
    queryKey: ["admin", "customer-emails", userId],
    queryFn: () => admin.getCustomerEmails(userId),
  })
  // A send over the customer's "no" waits for this confirmation.
  const [confirm, setConfirm] = useState<{ lic: LicenseRow; kind: string; extra: Extra } | null>(null)

  const sendMut = useMutation({
    mutationFn: (v: { lic: LicenseRow; kind: string; extra: Extra; override?: boolean }) =>
      admin.sendFollowup(v.lic.license_id, { kind: v.kind, ...v.extra, confirm_override: v.override }),
    onSuccess: (r) => {
      showToast(t("followups.queued", { email: r.followup.email }), "success")
      qc.invalidateQueries({ queryKey: ["admin", "customer-emails", userId] })
    },
    onError: (err, v) => {
      if (errorCode(err) === "OPTED_OUT") {
        setConfirm({ lic: v.lic, kind: v.kind, extra: v.extra })
        return
      }
      showToast(err instanceof Error ? err.message : String(err), "error")
    },
  })

  if (isLoading || !data) return <div className="h-48 bg-muted rounded-lg animate-pulse" />

  const optedOutAt = (lic: LicenseRow, kind: string) => {
    const cat = category(kind)
    return data.preferences.find((p) => p.product_id === lic.product_id && p.category === cat && p.state === "no")
      ?.set_at
  }

  return (
    <div className="space-y-4">
      {!data.email_configured && (
        <p className="text-sm text-amber-700 bg-amber-50 rounded-md p-3">{t("followups.emailNotConfigured")}</p>
      )}

      {data.licenses.length === 0 && (
        <Card>
          <CardContent className="py-8">
            <p className="text-sm text-muted-foreground text-center">{t("followups.noLicenses")}</p>
          </CardContent>
        </Card>
      )}

      {data.licenses.map((lic) => (
        <LicenseEmails
          key={lic.license_id}
          lic={lic}
          disabled={!data.email_configured || sendMut.isPending}
          onSend={(kind, extra) => sendMut.mutate({ lic, kind, extra })}
        />
      ))}

      <Card>
        <CardHeader className="pb-2">
          <CardTitle className="text-base">{t("followups.choices")}</CardTitle>
        </CardHeader>
        <CardContent className="text-sm space-y-1">
          {data.preferences.length === 0 ? (
            <p className="text-muted-foreground">{t("followups.noChoices")}</p>
          ) : (
            data.preferences.map((p) => (
              <div key={`${p.product_id}-${p.category}`} className="flex gap-3 items-center">
                <span className="w-40">
                  {data.licenses.find((l) => l.product_id === p.product_id)?.product || p.product_id}
                </span>
                <span className="w-24">{t(`followups.category.${p.category}` as TranslationKeys)}</span>
                <Badge className={p.state === "yes" ? "bg-emerald-100 text-emerald-800" : "bg-red-100 text-red-800"}>
                  {p.state === "yes" ? t("common.yes") : t("common.no")}
                </Badge>
                <span className="text-xs text-muted-foreground">
                  {formatDate(p.set_at)} · {p.source}
                </span>
              </div>
            ))
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader className="pb-2">
          <CardTitle className="text-base">{t("followups.history")}</CardTitle>
        </CardHeader>
        <CardContent className="text-sm space-y-1">
          {data.history.length === 0 ? (
            <p className="text-muted-foreground">{t("followups.noHistory")}</p>
          ) : (
            data.history.map((h) => (
              <div key={h.id} className="flex gap-3 items-center py-1 border-b last:border-0">
                <span className="text-xs text-muted-foreground w-36 shrink-0">{formatDate(h.created_at)}</span>
                <span className="w-48 shrink-0">{t(`followups.kind.${h.kind}` as TranslationKeys)}</span>
                <Badge variant="outline">{h.manual ? t("followups.byHand") : t("followups.automatic")}</Badge>
                <Badge className={statusClass(h.status)}>{t(`followups.status.${h.status}` as TranslationKeys)}</Badge>
                {h.override && <Badge className="bg-red-100 text-red-800">{t("followups.overridden")}</Badge>}
                {h.reason && <span className="text-xs text-muted-foreground truncate">{h.reason}</span>}
              </div>
            ))
          )}
        </CardContent>
      </Card>

      <AlertDialog open={!!confirm} onOpenChange={(o) => !o && setConfirm(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("followups.overrideTitle")}</AlertDialogTitle>
            <AlertDialogDescription>
              {confirm &&
                t("followups.overrideWarning", {
                  date: formatDate(optedOutAt(confirm.lic, confirm.kind) || ""),
                })}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <div className="flex justify-end gap-2 mt-4">
            <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => {
                if (confirm) sendMut.mutate({ ...confirm, override: true })
                setConfirm(null)
              }}
            >
              {t("followups.sendAnyway")}
            </AlertDialogAction>
          </div>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}

type Extra = { seat_id?: string; release_id?: string }

function category(kind: string): "news" | "reminders" | "" {
  if (kind.startsWith("news_")) return "news"
  if (kind.startsWith("followup_")) return "reminders"
  return ""
}

function statusClass(s: string) {
  switch (s) {
    case "sent":
      return "bg-emerald-100 text-emerald-800"
    case "queued":
      return "bg-blue-100 text-blue-800"
    case "dropped":
      return "bg-gray-100 text-gray-800"
    default:
      return "bg-red-100 text-red-800"
  }
}

function LicenseEmails({
  lic,
  disabled,
  onSend,
}: {
  lic: LicenseRow
  disabled: boolean
  onSend: (kind: string, extra: Extra) => void
}) {
  const { t } = useI18n()
  const [seat, setSeat] = useState(lic.invites[0]?.seat_id || "")
  const [release, setRelease] = useState(lic.releases[0]?.id || "")

  const row = (o: FollowupOption) => {
    const extra: Extra = {}
    if (o.kind === "followup_invite_pending") extra.seat_id = seat
    if (o.kind === "news_release") extra.release_id = release
    return (
      <div key={o.kind} className="flex items-center gap-3 py-1.5 border-b last:border-0">
        <span className="flex-1 min-w-0">
          <span className="text-sm">{t(`followups.kind.${o.kind}` as TranslationKeys)}</span>
          {!o.available && o.reason && <span className="block text-xs text-muted-foreground">{o.reason}</span>}
          {o.available && o.opted_out && (
            <span className="block text-xs text-amber-700">{t("followups.customerSaidNo")}</span>
          )}
        </span>
        {o.kind === "followup_invite_pending" && lic.invites.length > 1 && (
          <select className="text-xs border rounded px-1 py-0.5" value={seat} onChange={(e) => setSeat(e.target.value)}>
            {lic.invites.map((i) => (
              <option key={i.seat_id} value={i.seat_id}>
                {i.email}
              </option>
            ))}
          </select>
        )}
        {o.kind === "news_release" && lic.releases.length > 0 && (
          <select
            className="text-xs border rounded px-1 py-0.5"
            value={release}
            onChange={(e) => setRelease(e.target.value)}
          >
            {lic.releases.map((r) => (
              <option key={r.id} value={r.id}>
                {r.version}
              </option>
            ))}
          </select>
        )}
        <Button size="sm" variant="outline" disabled={disabled || !o.available} onClick={() => onSend(o.kind, extra)}>
          <Send className="h-3.5 w-3.5 mr-1" /> {t("followups.sendNow")}
        </Button>
      </div>
    )
  }

  return (
    <Card>
      <CardHeader className="pb-2">
        <CardTitle className="text-base">
          {lic.product} · {lic.plan}{" "}
          <Badge variant="secondary" className="ml-1">
            {t(`status.${lic.status}` as TranslationKeys)}
          </Badge>
        </CardTitle>
      </CardHeader>
      <CardContent>{lic.options.map(row)}</CardContent>
    </Card>
  )
}
