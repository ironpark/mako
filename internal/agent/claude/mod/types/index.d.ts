// What the mod has Claude Code keep for it, past a reload of the mod: the ID
// of the last message handed to the session.
export type MakoLiveMessageID = number

declare module 'claude-code' {
  interface PluginState {
    'mako-live': { handedOver: MakoLiveMessageID }
  }
}
