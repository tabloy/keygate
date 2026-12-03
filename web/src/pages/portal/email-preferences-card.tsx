import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Mail } from "lucide-react"
import { showToast } from "@/components/toast"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { useI18n } from "@/i18n"
import { portal } from "@/lib/api"

// The customer's two email switches per product: news and offers, and
// setup and service reminders. Unset news means "never asked", shown
// off; unset reminders mean on (they are sent unless turned off).
export function EmailPreferencesCard() {
  const { t } = useI18n()
  const qc = useQueryClient()
  const { data } = useQuery({ queryKey: ["portal", "email-preferences"], queryFn: portal.emailPreferences })
  const mut = useMutation({
    mutationFn: portal.setEmailPreference,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["portal", "email-preferences"] })
      showToast(t("portal.emailPrefsSaved"), "success")
    },
    onError: (e: Error) => showToast(e.message, "error"),
  })
  const rows = data?.products || []
  if (rows.length === 0) return null
  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <Mail className="h-4 w-4" /> {t("portal.emailPrefs")}
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-4">
        {rows.map((r) => (
          <div key={r.product_id} className="space-y-2">
            {rows.length > 1 && <p className="text-sm font-medium">{r.product}</p>}
            {(
              [
                ["news", r.news === "yes", "portal.emailPrefsNews"],
                ["reminders", r.reminders !== "no", "portal.emailPrefsReminders"],
              ] as const
            ).map(([category, on, label]) => (
              <label key={category} className="flex items-center gap-3 text-sm">
                <input
                  type="checkbox"
                  className="h-4 w-4 rounded border-input accent-primary"
                  checked={on}
                  disabled={mut.isPending}
                  onChange={(e) =>
                    mut.mutate({ product_id: r.product_id, category, state: e.target.checked ? "yes" : "no" })
                  }
                />
                {t(label)}
              </label>
            ))}
          </div>
        ))}
      </CardContent>
    </Card>
  )
}
