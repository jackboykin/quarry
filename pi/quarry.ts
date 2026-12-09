import type { ExtensionAPI } from '@earendil-works/pi-coding-agent';

export default function (pi: ExtensionAPI) {
  let usage: string | undefined;
  pi.on('before_agent_start', async (event) => {
    usage ??= await pi.exec('quarry', ['-h'], { timeout: 5000 }).then(
      (r) => (r.stdout + r.stderr).trim(),
      () => '',
    );
    if (usage) event.systemPromptOptions.sections.quarry = usage;
  });
}
