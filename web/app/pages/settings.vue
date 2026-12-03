<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref } from "vue";
import type { Settings, Token } from "../types";
import { errorMessage, request } from "../utils/api";
import { MIN_PASSWORD, passwordStrength } from "../utils/password-strength";
import { examplePostUrl, fetchCommand, siteFiles } from "../utils/site";
import { collapsedRows, toggleLabel, visibleRows } from "../utils/collapse";
import { everyLabel, snapshotState } from "../utils/backup";
import { themeOptions } from "../utils/theme";
import { editedLabel, exactTime } from "../utils/time";

useHead({ title: "Settings" });
const toast = useToast();
const theme = usePreferredTheme();
const { enabled: shortcutsEnabled } = useEnabledShortcuts();

// The website, backup and deploy sections are for admins; the server refuses
// authors there, so they are not shown (nor their data fetched).
const { state: session, isAdmin } = useCurrentSession();
const {
  enabled: updatesEnabled,
  update,
  visible: updateVisible,
  dismiss,
} = useAvailableUpdate();
const { now } = useCurrentTime();
const settings = ref<Settings | null>(null);
const tokens = ref<Token[] | null>(null);
const error = ref("");

const snapshotStatus = computed(() =>
  snapshotState(settings.value?.snapshot, Date.now(), settings.value?.schedule),
);

const load = async () => {
  try {
    const [s, t] = await Promise.all([
      isAdmin.value ? request<Settings>("/api/settings") : null,
      request<{ items: Token[] }>("/api/tokens"),
    ]);
    settings.value = s;
    tokens.value = t.items;
  } catch (cause) {
    error.value = errorMessage(cause);
  }
};
onMounted(load);

// Account
const current = ref("");
const next = ref("");
const repeat = ref("");
const passwordBusy = ref(false);
const passwordError = ref("");
const strength = computed(() => passwordStrength(next.value));
const mismatch = computed(() => repeat.value !== "" && next.value !== repeat.value);
const changePassword = async () => {
  if (mismatch.value) return;
  passwordBusy.value = true;
  passwordError.value = "";
  try {
    await request("/api/account/password", "POST", {
      current: current.value,
      next: next.value,
    });
    current.value = next.value = repeat.value = "";
    toast.add({
      title: "Password changed",
      description:
        "Other browsers and terminal logins were signed out. Build tokens keep working.",
      color: "success",
    });
    await load();
  } catch (cause) {
    passwordError.value = errorMessage(cause);
  } finally {
    passwordBusy.value = false;
  }
};

// Tokens
const cliTokens = computed(() => tokens.value?.filter((t) => t.scope === "write") ?? []);
const buildTokens = computed(
  () => tokens.value?.filter((t) => t.scope === "export") ?? [],
);
const showAllCli = ref(false);
const shownCli = computed(() => visibleRows(cliTokens.value, showAllCli.value));
const revoking = ref<Token | null>(null);
const revoke = async () => {
  const token = revoking.value;
  revoking.value = null;
  if (!token) return;
  try {
    await request(`/api/tokens/${token.id}`, "DELETE");
    tokens.value = tokens.value?.filter((t) => t.id !== token.id) ?? null;
    toast.add({
      title: "Access revoked",
      description: `${token.name} can no longer reach BurzBlog.`,
      color: "success",
    });
  } catch (cause) {
    toast.add({
      title: "Could not revoke",
      description: errorMessage(cause),
      color: "error",
    });
  }
};

const creatingBuild = ref(false);
const buildName = ref("Site build");
const newSecret = ref<Token | null>(null);
const newTokenButton = ref<{ $el: HTMLElement } | null>(null);
// The form replaces the button, so Cancel hands focus back to it.
const cancelBuildToken = async () => {
  creatingBuild.value = false;
  await nextTick();
  newTokenButton.value?.$el.focus();
};
const createBuildToken = async () => {
  try {
    const token = await request<Token>("/api/tokens", "POST", {
      name: buildName.value,
      scope: "export",
    });
    newSecret.value = token;
    tokens.value = [{ ...token, secret: undefined }, ...(tokens.value ?? [])];
    creatingBuild.value = false;
  } catch (cause) {
    toast.add({
      title: "Could not create the token",
      description: errorMessage(cause),
      color: "error",
    });
  }
};

// Deploys
const deploying = ref(false);
let poll: ReturnType<typeof setInterval> | undefined;
const rebuild = async () => {
  deploying.value = true;
  try {
    const status = await request<Settings["deploy"]>("/api/deploy", "POST", {});
    if (settings.value) settings.value.deploy = status;
    clearInterval(poll);
    poll = setInterval(async () => {
      const s = await request<Settings>("/api/settings").catch(() => null);
      if (s && settings.value) settings.value.deploy = s.deploy;
      if (s && !s.deploy.pending && !s.deploy.running && !s.deploy.retrying) {
        clearInterval(poll);
        deploying.value = false;
      }
    }, 1500);
  } catch (cause) {
    deploying.value = false;
    toast.add({
      title: "Could not start a rebuild",
      description: errorMessage(cause),
      color: "error",
    });
  }
};
onUnmounted(() => clearInterval(poll));

const origin = computed(
  () =>
    settings.value?.origin ??
    (typeof window === "undefined" ? "" : window.location.origin),
);
const exportCommand = computed(
  () =>
    `curl -fsSL -H "Authorization: Bearer $BURZBLOG_TOKEN" \\\n  ${origin.value}/api/export.tar.gz | tar -xz -C content/blogs`,
);
const site = computed(() => settings.value?.site);
const feedFiles = computed(() => (site.value ? siteFiles(site.value) : []));
const scopeUse = (t: Token) =>
  t.lastUsedAt
    ? `Last used ${editedLabel(t.lastUsedAt, now.value).toLowerCase()}`
    : "Never used";
</script>

<template>
  <div class="content settings">
    <div class="page-head">
      <div>
        <h1 class="page-title">Settings</h1>
        <p class="muted">
          Signed in as {{ session.username }} ({{ session.role }}) on {{ origin }}
        </p>
      </div>
    </div>
    <p v-if="error" class="alert" role="alert">{{ error }}</p>
    <div v-if="isAdmin && updateVisible" class="update-notice" role="status">
      <div>
        <p>
          <strong>BurzBlog v{{ updateVisible.latest }} is available</strong> (you run v{{
            updateVisible.current
          }}) —
          <a :href="updateVisible.url" target="_blank" rel="noopener noreferrer"
            >release notes</a
          >
        </p>
        <p class="muted">
          On a server with systemd, run <code class="mono">sudo burzblog upgrade</code>
          and restart the service. With containers, pull the new image and recreate the
          container.
        </p>
      </div>
      <UButton
        color="neutral"
        variant="ghost"
        size="sm"
        icon="i-lucide-x"
        aria-label="Dismiss this notice"
        @click="dismiss"
      />
    </div>

    <section class="settings-section" aria-labelledby="terminal-heading">
      <div class="settings-aside">
        <h2 id="terminal-heading" class="section-title">Write from your terminal</h2>
        <p class="muted">
          Use your own editor. The <span class="mono">burzblog</span> command downloads a
          post, opens it in <span class="mono">$EDITOR</span> and saves it back here when
          you close the file.
        </p>
        <p class="field-hint">
          <a
            href="https://github.com/weburz/burzblog/releases/latest"
            target="_blank"
            rel="noopener noreferrer"
            >Download burzblog</a
          >
          for Linux, macOS, Windows or Raspberry Pi, then run these commands.
          <a
            href="https://github.com/weburz/burzblog/blob/main/docs/terminal.md"
            target="_blank"
            rel="noopener noreferrer"
            >Terminal guide</a
          >
        </p>
      </div>
      <div class="settings-main">
        <CopyField
          label="Commands to connect a computer"
          multiline
          :value="`burzblog login ${origin}\nburzblog list\nburzblog edit <slug>`"
        />
        <h3 class="sub-title">Connected computers</h3>
        <p v-if="tokens && !cliTokens.length" class="muted">
          None yet. Each computer that runs
          <span class="mono">burzblog login</span> appears here.
        </p>
        <ul v-else class="token-list">
          <li v-for="t in shownCli" :key="t.id" class="token-row">
            <UIcon name="i-lucide-laptop" class="size-5 text-[var(--bb-text-2)]" />
            <div class="token-main">
              <span class="token-name">{{ t.name }}</span>
              <span class="muted"
                >{{ t.username }}, added {{ exactTime(t.createdAt) }}.
                {{ scopeUse(t) }}.</span
              >
            </div>
            <UButton
              color="error"
              variant="ghost"
              size="sm"
              :aria-label="`Revoke ${t.name}`"
              @click="revoking = t"
              >Revoke</UButton
            >
          </li>
        </ul>
        <UButton
          v-if="cliTokens.length > collapsedRows"
          color="neutral"
          variant="ghost"
          size="sm"
          :aria-expanded="showAllCli"
          @click="showAllCli = !showAllCli"
          >{{ toggleLabel(cliTokens.length, showAllCli) }}</UButton
        >
      </div>
    </section>

    <section v-if="isAdmin" class="settings-section" aria-labelledby="site-heading">
      <div class="settings-aside">
        <h2 id="site-heading" class="section-title">Your website</h2>
        <p class="muted">
          Connect the site your readers visit. It downloads your published posts each time
          it builds, and BurzBlog can start that build whenever you publish.
        </p>
        <p class="field-hint">
          <a
            href="https://github.com/weburz/burzblog/blob/main/docs/publishing.md"
            target="_blank"
            rel="noopener noreferrer"
            >Step-by-step guide</a
          >
        </p>
      </div>
      <div class="settings-main">
        <h3 class="sub-title">1. Let your site download posts</h3>
        <p class="muted">
          Your site's build uses a build token to fetch published posts. It can only read
          published posts: it cannot edit anything or see drafts. Create one and save it
          as a secret environment variable in your host, such as Vercel.
        </p>

        <div v-if="newSecret" class="secret-reveal" role="alert">
          <p><strong>Copy this token now.</strong> It is shown only once.</p>
          <CopyField label="New build token" :value="newSecret.secret ?? ''" />
          <p class="field-hint">Then fetch posts in your build step:</p>
          <CopyField label="Build command" multiline :value="exportCommand" />
          <UButton color="neutral" variant="ghost" size="sm" @click="newSecret = null"
            >I have saved it</UButton
          >
        </div>

        <form v-if="creatingBuild" class="inline-form" @submit.prevent="createBuildToken">
          <div class="field flex-1">
            <label for="build-name">Name</label>
            <UInput
              id="build-name"
              v-model="buildName"
              required
              maxlength="100"
              autofocus
              class="w-full"
            />
          </div>
          <UButton type="submit" color="secondary">Create token</UButton>
          <UButton color="neutral" variant="ghost" @click="cancelBuildToken"
            >Cancel</UButton
          >
        </form>
        <UButton
          v-else-if="!newSecret"
          ref="newTokenButton"
          color="neutral"
          variant="outline"
          icon="i-lucide-key-round"
          @click="creatingBuild = true"
          >New build token</UButton
        >

        <ul v-if="buildTokens.length" class="token-list">
          <li v-for="t in buildTokens" :key="t.id" class="token-row">
            <UIcon name="i-lucide-package" class="size-5 text-[var(--bb-text-2)]" />
            <div class="token-main">
              <span class="token-name">{{ t.name }}</span>
              <span class="muted"
                >Added {{ exactTime(t.createdAt) }}. {{ scopeUse(t) }}.</span
              >
            </div>
            <UButton
              color="error"
              variant="ghost"
              size="sm"
              :aria-label="`Revoke ${t.name}`"
              @click="revoking = t"
              >Revoke</UButton
            >
          </li>
        </ul>

        <h3 class="sub-title">2. Rebuild your site when you publish</h3>
        <div
          v-if="settings"
          class="deploy-card"
          :data-state="settings.deploy.lastStatus || 'none'"
        >
          <template v-if="settings.deploy.configured">
            <div>
              <p class="deploy-title">
                <UIcon
                  :name="
                    settings.deploy.lastStatus === 'failed'
                      ? 'i-lucide-circle-alert'
                      : 'i-lucide-rocket'
                  "
                  class="size-4"
                />
                <template v-if="settings.deploy.pending || settings.deploy.running"
                  >Rebuild requested…</template
                >
                <template v-else-if="settings.deploy.retrying"
                  >The last rebuild request failed; trying again shortly…</template
                >
                <template v-else-if="settings.deploy.lastStatus === 'ok'"
                  >Last rebuild requested
                  {{ editedLabel(settings.deploy.lastAt!, now).toLowerCase() }}</template
                >
                <template v-else-if="settings.deploy.lastStatus === 'failed'"
                  >The last rebuild request failed</template
                >
                <template v-else>Rebuilds run automatically after you publish</template>
              </p>
              <p v-if="settings.deploy.lastError" class="field-error">
                {{ settings.deploy.lastError }}
              </p>
            </div>
            <UButton
              color="neutral"
              variant="outline"
              icon="i-lucide-refresh-cw"
              :loading="deploying"
              @click="rebuild"
              >Rebuild now</UButton
            >
          </template>
          <div v-else>
            <p class="deploy-title">
              <UIcon name="i-lucide-circle-pause" class="size-4" />Not set up yet
            </p>
            <p class="muted">
              New posts appear on your site only after it rebuilds, so for now redeploy it
              by hand after publishing. To make it automatic, copy your host's deploy hook
              URL (on Vercel: Project, Settings, Git, Deploy Hooks) and have whoever runs
              this BurzBlog server set it as
              <span class="mono">BURZBLOG_DEPLOY_HOOK</span>, then restart BurzBlog.
            </p>
          </div>
        </div>

        <h3 class="sub-title">3. Feeds and sitemap</h3>
        <div
          v-if="settings"
          class="deploy-card"
          :data-state="site?.configured ? 'ok' : 'none'"
        >
          <div v-if="site?.configured">
            <p class="deploy-title">
              <UIcon name="i-lucide-rss" class="size-4" />Feeds are ready for
              {{ site.url }}
            </p>
            <p class="muted">
              Posts link to <span class="mono">{{ examplePostUrl(site) }}</span>. Your
              site's build can fetch these files with a build token, and the download from
              step 1 contains them too:
            </p>
            <ul class="feed-list">
              <li v-for="file in feedFiles" :key="file.path">
                <CopyField
                  :label="file.name"
                  multiline
                  :value="fetchCommand(origin, file)"
                />
              </li>
            </ul>
          </div>
          <div v-else>
            <p class="deploy-title">
              <UIcon name="i-lucide-circle-pause" class="size-4" />Not set up yet
            </p>
            <p class="muted">
              An RSS, Atom and JSON feed and a sitemap are made for your website to
              publish, but they need its public address for absolute links. Have whoever
              runs this BurzBlog server set
              <span class="mono">BURZBLOG_SITE_URL</span> (for example
              <span class="mono">https://example.com</span>), and optionally
              <span class="mono">BURZBLOG_SITE_TITLE</span>,
              <span class="mono">BURZBLOG_POST_PATH</span> and
              <span class="mono">BURZBLOG_TAG_PATH</span>, then restart BurzBlog. It is
              read-only here.
            </p>
          </div>
        </div>
      </div>
    </section>

    <section v-if="isAdmin" class="settings-section" aria-labelledby="updates-heading">
      <div class="settings-aside">
        <h2 id="updates-heading" class="section-title">Updates</h2>
        <p class="muted">
          BurzBlog can look for a newer release once a day. Off by default.
        </p>
      </div>
      <div class="settings-main">
        <p v-if="!updatesEnabled" class="muted">
          Update checks are off. To turn them on, start BurzBlog with
          <span class="mono">--check-updates</span> or set
          <span class="mono">BURZBLOG_CHECK_UPDATES=true</span>, then restart. It sends
          one request to GitHub that carries only the BurzBlog version.
        </p>
        <p v-else-if="!update" class="muted">
          Update checks are on. No answer yet; the first check runs shortly after BurzBlog
          starts.
        </p>
        <p v-else-if="update.available" class="muted">
          Version {{ update.latest }} is available; you run {{ update.current }}.
        </p>
        <p v-else class="muted">
          You run the latest version ({{ update.current }}). Last checked
          {{ editedLabel(update.checkedAt, now).toLowerCase() }}.
        </p>
      </div>
    </section>

    <section v-if="isAdmin" class="settings-section" aria-labelledby="backup-heading">
      <div class="settings-aside">
        <h2 id="backup-heading" class="section-title">Backup</h2>
        <p class="muted">
          A full snapshot is this whole blog in one file: every post and earlier version,
          accounts and uploads. Nothing else on the machine is included. It restores onto
          a new server.
        </p>
      </div>
      <div class="settings-main">
        <div
          v-if="settings"
          class="deploy-card"
          :data-state="snapshotStatus === 'ok' ? 'ok' : 'failed'"
        >
          <div>
            <p class="deploy-title">
              <UIcon
                :name="
                  snapshotStatus === 'ok'
                    ? 'i-lucide-shield-check'
                    : 'i-lucide-circle-alert'
                "
                class="size-4"
              />
              <template v-if="snapshotStatus === 'failed'"
                >The last automatic snapshot failed
                {{
                  editedLabel(settings.schedule!.lastErrorAt!, now).toLowerCase()
                }}</template
              >
              <template v-else-if="settings.snapshot"
                >Last full snapshot
                {{ editedLabel(settings.snapshot.at, now).toLowerCase() }}</template
              >
              <template v-else>No full snapshot yet</template>
            </p>
            <p v-if="snapshotStatus === 'failed'" class="field-error">
              {{ settings.schedule!.lastError }}
            </p>
            <p v-if="settings.snapshot" class="muted">
              <span class="mono">{{ settings.snapshot.file }}</span>,
              {{ exactTime(settings.snapshot.at) }}.
              <template v-if="snapshotStatus === 'stale'">
                Everything written since then is lost if this server's disk is.
              </template>
            </p>
            <p v-else class="muted">
              If this server's disk is lost, every post, its history, the accounts and the
              uploads go with it.
            </p>
            <p
              v-if="snapshotStatus !== 'failed' && settings.schedule?.warning"
              class="field-error"
            >
              It was stored, but: {{ settings.schedule.warning }}
            </p>
            <p v-if="settings.schedule" class="muted">
              Automatic {{ everyLabel(settings.schedule.everySeconds) }} to
              <span class="mono">{{ settings.schedule.to }}</span
              >{{ settings.schedule.keep ? `, keeping ${settings.schedule.keep}` : ""
              }}{{ settings.schedule.encrypted ? ", encrypted" : ", not encrypted" }}.
              <template v-if="settings.schedule.running">Making one now.</template>
              <template v-else-if="settings.schedule.nextAt"
                >Next {{ exactTime(settings.schedule.nextAt) }}.</template
              >
            </p>
            <p v-else-if="snapshotStatus !== 'ok'" class="muted">
              Have whoever runs this server turn on automatic snapshots (<span
                class="mono"
                >BURZBLOG_SNAPSHOT_EVERY=24h</span
              >, to a folder or S3-compatible storage) or schedule
              <span class="mono">burzblog snapshot create</span>; see
              <a
                href="https://github.com/weburz/burzblog/blob/main/docs/self-hosting.md#backups"
                target="_blank"
                rel="noopener noreferrer"
                >Backups in the self-hosting guide</a
              >. Only snapshots BurzBlog makes show here.
            </p>
          </div>
        </div>
        <div>
          <UButton
            as="a"
            href="/api/backup.tar.gz"
            external
            download
            color="neutral"
            variant="outline"
            icon="i-lucide-download"
            >Download all posts</UButton
          >
        </div>
        <p class="field-hint">
          Every current post, drafts and archived ones included, as Markdown files with
          the uploads. Earlier versions and accounts are only in a full snapshot.
        </p>
      </div>
    </section>

    <section class="settings-section" aria-labelledby="appearance-heading">
      <div class="settings-aside">
        <h2 id="appearance-heading" class="section-title">Appearance</h2>
        <p class="muted">
          Saved in this browser. System follows your computer's setting. Turn off keyboard
          shortcuts if single keys get in your way.
        </p>
      </div>
      <div class="settings-main">
        <div class="segment" role="radiogroup" aria-labelledby="appearance-heading">
          <button
            v-for="option in themeOptions"
            :key="option.value"
            type="button"
            role="radio"
            class="segment-item"
            :aria-checked="theme.preference.value === option.value"
            @click="theme.preference.value = option.value"
          >
            <UIcon :name="option.icon" class="size-4" aria-hidden="true" />
            {{ option.label }}
          </button>
        </div>
        <USwitch
          v-model="shortcutsEnabled"
          label="Keyboard shortcuts"
          description="Single keys on the posts list (n and /) and ? for the shortcut list. Shortcuts with Ctrl or Cmd always work."
        />
      </div>
    </section>

    <section class="settings-section" aria-labelledby="account-heading">
      <div class="settings-aside">
        <h2 id="account-heading" class="section-title">Password</h2>
        <p class="muted">
          Changing it signs out every other browser and every computer that ran
          <code>burzblog login</code>. Build tokens keep working.
        </p>
      </div>
      <form class="settings-main password-form" @submit.prevent="changePassword">
        <input
          type="text"
          autocomplete="username"
          :value="session.username"
          hidden
          readonly
        />
        <div class="field">
          <label for="pw-current">Current password</label>
          <PasswordInput
            id="pw-current"
            v-model="current"
            autocomplete="current-password"
            required
          />
        </div>
        <div class="field">
          <label for="pw-next">New password</label>
          <PasswordInput
            id="pw-next"
            v-model="next"
            autocomplete="new-password"
            required
            :minlength="MIN_PASSWORD"
            describedby="pw-next-hint"
          />
          <p id="pw-next-hint" class="field-hint">
            At least {{ MIN_PASSWORD }} characters. A few unrelated words work well.
          </p>
          <p
            class="field-hint strength"
            :class="`strength-${strength.level}`"
            role="status"
            aria-live="polite"
          >
            <template v-if="strength.level !== 'empty'"
              >{{ strength.length }} characters. {{ strength.hint }}</template
            >
          </p>
        </div>
        <div class="field">
          <label for="pw-repeat">Repeat new password</label>
          <PasswordInput
            id="pw-repeat"
            v-model="repeat"
            autocomplete="new-password"
            required
            :invalid="mismatch"
            :describedby="mismatch ? 'pw-repeat-error' : undefined"
          />
          <p v-if="mismatch" id="pw-repeat-error" class="field-error">
            The two new passwords are different.
          </p>
        </div>
        <p v-if="passwordError" class="alert" role="alert">{{ passwordError }}</p>
        <div>
          <UButton type="submit" :loading="passwordBusy" :disabled="mismatch"
            >Change password</UButton
          >
        </div>
      </form>
    </section>

    <TwoFactorSection />
    <TagLabelsSection v-if="isAdmin" />

    <p v-if="settings" class="list-foot muted">BurzBlog {{ settings.version }}</p>

    <ConfirmDialog
      :open="revoking !== null"
      :title="`Revoke ${revoking?.name ?? 'this token'}?`"
      :body="
        revoking?.scope === 'export'
          ? 'Builds using this token will fail until you give them a new one.'
          : 'That computer will need to run burzblog login again.'
      "
      confirm-label="Revoke"
      confirm-color="error"
      @update:open="(v: boolean) => !v && (revoking = null)"
      @confirm="revoke"
    />
  </div>
</template>
