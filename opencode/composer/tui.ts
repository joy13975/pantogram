import { Plugin } from "@opencode/plugin/tui"
import { mkdirSync, renameSync, rmSync, writeFileSync } from "node:fs"
import { homedir } from "node:os"
import { join } from "node:path"
import { resolveRoute } from "./model-route.mjs"

type Selection = { providerID: string; id: string; variant?: string; observedAt: number }

export default Plugin.define({
  id: "pantogram.composer",
  setup(context) {
    const directory = join(homedir(), ".local/share/pantogram/opencode-tui")
    mkdirSync(directory, { recursive: true, mode: 0o700 })
    const path = join(directory, `${process.pid}.json`)
    const staging = path + ".new"
    const selections = new Map<string, Selection | null>()
    let previous = ""
    let writtenAt = 0

    function observe() {
      const route = context.ui.router.current()
      const open = new Set<string>()
      if (context.ui.tabs.enabled()) {
        for (const tab of context.ui.tabs.list()) open.add(tab.sessionID)
      }
      if (route.type === "session") {
        open.add(route.sessionID)
        const model = context.ui.model.current()
        const last = selections.get(route.sessionID)
        if (!model) {
          selections.set(route.sessionID, null)
        } else if (last?.providerID !== model.providerID || last.id !== model.modelID || last.variant !== model.variant) {
          selections.set(route.sessionID, { providerID: model.providerID, id: model.modelID,
            variant: model.variant, observedAt: Date.now() })
        }
      }
      for (const session of selections.keys()) {
        if (!open.has(session)) selections.delete(session)
      }
      const snapshot = JSON.stringify({ sessions: Object.fromEntries([...open].map(id => [id, selections.get(id) ?? null])) })
      if (snapshot === previous && Date.now() - writtenAt < 10_000) return
      writeFileSync(staging, snapshot, { mode: 0o600 })
      renameSync(staging, path)
      previous = snapshot
      writtenAt = Date.now()
    }

    async function switchTo(text: string) {
      const location = context.location ?? context.data.location.default()
      const model = resolveRoute(text, (await context.client.model.list({ location })).data)
      const route = context.ui.router.current()
      if (route.type === "session") {
        await context.client.session.switchModel({ sessionID: route.sessionID, model })
        return
      }
      const created = await context.client.session.create({ location, model })
      context.ui.router.navigate({ type: "session", sessionID: created.id })
    }

    context.keymap.layer(() => ({
      mode: "global",
      priority: 10,
      commands: [
        {
          id: "pantogram.model",
          title: "Switch model",
          slash: {
            name: "model",
            // The slash menu runs a command on Enter only if it takes no arguments, so claim them only once a route is being typed.
            get arguments() {
              return context.renderer.currentFocusedEditor?.plainText.startsWith("/model ") === true
            },
          },
          run(input) {
            const route = typeof input === "string" ? input.trim() : ""
            if (!route) {
              context.keymap.dispatch("model.list")
              return
            }
            switchTo(route).catch((error) => context.ui.toast.show({
              title: "Model not switched",
              message: error instanceof Error ? error.message : String(error),
              variant: "error",
            }))
          },
        },
      ],
    }))

    const timer = setInterval(observe, 1000)
    return () => {
      clearInterval(timer)
      rmSync(path, { force: true })
    }
  },
})
