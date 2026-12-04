import { useMutation, useQuery } from "@tanstack/react-query"
import { CheckCircle2, MailX, XCircle } from "lucide-react"
import { Link, useSearchParams } from "react-router-dom"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { useSiteConfig } from "@/hooks/use-site-config"
import { useI18n } from "@/i18n"
import { emailPreferences } from "@/lib/api"

// The page behind the "turn these emails off" link in a follow-up email.
// Opening it changes nothing (mail scanners open links): the customer
// presses the button, and can undo it straight away.
export default function EmailPreferencesPage() {
  const { t } = useI18n()
  const [params] = useSearchParams()
  const token = params.get("t") || ""

  const info = useQuery({
    queryKey: ["email-preferences", token],
    queryFn: () => emailPreferences.get(token),
    enabled: !!token,
    retry: false,
    meta: { ownErrors: true },
  })
  const setMut = useMutation({
    mutationFn: (state: "yes" | "no") => emailPreferences.set(token, state),
    meta: { ownErrors: true },
    onSuccess: () => info.refetch(),
  })

  if (!token || info.isError) {
    return (
      <Shell>
        <Card className="max-w-md">
          <CardHeader>
            <CardTitle className="flex items-center gap-2">
              <XCircle className="h-5 w-5 text-destructive" />
              {t("emailPrefs.invalid")}
            </CardTitle>
            <CardDescription>{t("emailPrefs.invalidDesc")}</CardDescription>
          </CardHeader>
        </Card>
      </Shell>
    )
  }
  if (!info.data) {
    return (
      <Shell>
        <p className="text-sm text-muted-foreground">{t("common.loading")}</p>
      </Shell>
    )
  }

  const d = info.data
  const what = t(d.category === "news" ? "emailPrefs.what.news" : "emailPrefs.what.reminders", { product: d.product })
  const off = d.state === "no"
  return (
    <Shell>
      <Card className="max-w-md">
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            {off ? <CheckCircle2 className="h-5 w-5 text-emerald-600" /> : <MailX className="h-5 w-5" />}
            {off ? t("emailPrefs.offTitle") : t("emailPrefs.askTitle")}
          </CardTitle>
          <CardDescription>
            {off
              ? t("emailPrefs.offDesc", { what, email: d.email })
              : t("emailPrefs.askDesc", { what, email: d.email })}
          </CardDescription>
        </CardHeader>
        <CardContent>
          {setMut.isError && <p className="mb-3 text-sm text-destructive">{t("emailPrefs.failed")}</p>}
          {off && d.can_undo ? (
            <Button variant="outline" disabled={setMut.isPending} onClick={() => setMut.mutate("yes")}>
              {t("emailPrefs.undo")}
            </Button>
          ) : off ? (
            // A "no" given in the account is changed there: this link can
            // only take back a "no" it recorded itself.
            <p className="text-sm text-muted-foreground">
              {t("emailPrefs.changeInAccount")}{" "}
              <Link to="/portal/account" className="underline">
                {t("emailPrefs.yourAccount")}
              </Link>
            </p>
          ) : (
            <Button disabled={setMut.isPending} onClick={() => setMut.mutate("no")}>
              {t("emailPrefs.turnOff")}
            </Button>
          )}
        </CardContent>
      </Card>
    </Shell>
  )
}

function Shell({ children }: { children: React.ReactNode }) {
  const { attribution_text, attribution_url } = useSiteConfig()
  return (
    <div className="min-h-screen flex flex-col items-center justify-center p-4">
      {children}
      {/* Attribution required by AGPL v3 Section 7(b) — see NOTICE */}
      <a
        href={attribution_url}
        target="_blank"
        rel="noopener noreferrer"
        className="mt-4 text-[10px] text-muted-foreground/40 hover:text-muted-foreground transition-colors"
      >
        {attribution_text}
      </a>
    </div>
  )
}
