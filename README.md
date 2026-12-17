# FFmultistream

FFmultistream receives a stream from OBS (or any RTMP source), runs it through your local FFmpeg, and forwards it to multiple RTMP destinations such as YouTube, Twitch or Kick at the same time.

The UI is a Go-template web app. By default it opens `http://127.0.0.1:8765` in your browser.

## Requirements

- `FFmpeg` installed and available on `PATH`.
- `OBS` or another RTMP-capable streaming program.
- More than enough upload bandwidth to send the stream to every enabled destination simultaneously.

## Usage

### Start FFmultistream

Run the application. On the first run it creates a UI login with the username `admin` and a random password, and prints them in the terminal. These credentials are stored in the config file:

- Linux: `~/.config/FFmultistream/config.toml`

The config file also contains destination stream keys and the optional YouTube API key. Keep it private.

### OBS settings

For the default origin, use these OBS settings:

- **Service:** Custom
- **Server:** `rtmp://127.0.0.1:1935/live`

That publishes to the default origin URL `rtmp://127.0.0.1:1935/live`. For a remote OBS machine, use the hostname or IP of the machine running FFmultistream instead of `127.0.0.1`.

Start the origin in the web UI **before** clicking **Start Streaming** in OBS. FFmpeg is listening for the connection, so OBS will not find the listener otherwise.

### Origins and destinations

- Each **origin** is an RTMP input with its own FFmpeg process and its own listen URL. Add one with the **+** button next to **Origins**.
- Each origin has its own **Destinations**. Use the **+** button next to **Destinations** to add an RTMP base URL and stream key.
- Use **Pause** / **Resume** to include or exclude a destination without deleting it.(I do not recommend to do this while live, because it will affect the other streams)
- Use **Logs** to inspect that origin's FFmpeg output.
- Press **Start** on an origin to start its FFmpeg process and **Stop** to end it. Changes to an origin take effect on the next start.
- When you finish streaming, stop the stream in OBS first and then press **Stop** in the web UI. This lets the services see a clean end instead of a dropped connection.(Probably...)

The FFmpeg listener receives the OBS stream and forwards it without re-encoding. Services may take a few seconds to begin receiving it.

## Unified chat

The **Chat** tab combines **Twitch**, **YouTube** and **Kick** live chat in one feed. Every message is tagged with its source platform.

Open the settings with the **Chat Settings** button. The panel is hidden again after saving.

- **Twitch:** enter a channel name or a `www.twitch.tv` URL. Public chat is read anonymously over IRC; no Twitch login or OAuth token is required.
- **Kick:** enter a channel name or a `kick.com` URL. Public chat is read anonymously over Kick's realtime chat feed; no Kick login is required.
- **YouTube:** enter a live video URL/ID and a **YouTube Data API v3** key. Enable the *YouTube Data API v3* in Google Cloud and create an API key. The key is stored in `config.toml`, and chat polling consumes API quota.
- Set the **YouTube poll interval** in Chat Settings (2–60 seconds). The connector honors YouTube's recommended polling interval when it is longer than the configured value.
- Quota resets at midnight Pacific Time. Creating another API key in the same Google Cloud project does not add quota. When the daily limit is reached, YouTube chat pauses until the reset and shows `quota exceeded`.
- YouTube chat only works while the video is live and has an accessible live chat.
- Connection state for each configured source is shown above the feed.
- Changing a chat source or the YouTube poll interval restarts the connectors immediately. Changing only the overlay theme or emote providers does not restart them; reload the OBS browser source after a theme change.
- The feed pauses auto-scrolling when you scroll up and shows a resume button while paused.

### Emotes

7TV, BetterTTV (BTTV) and FrankerFaceZ (FFZ) emotes can be enabled independently under **Chat Settings**. All three are enabled by default.

Global and channel emotes are matched by code in Twitch, Kick and YouTube messages, in both the chat feed and the OBS overlay. Native Kick emotes are rendered from the chat message data. Channel emotes load after Twitch connects and reports the channel ID.

### OBS browser source

1. Open **Chat**, click **Chat Settings**, and copy the **Browser source URL** under **OBS overlay**.
2. In OBS, add a **Browser** source and paste the URL.
3. Set the width and height to your canvas and leave the background transparent.
4. The overlay is anchored to the bottom and shows the most recent 15 messages, oldest first. Each message uses two lines: the platform, flags and author, then the message contents.

Choose an overlay theme under **Chat Settings**:

- **Default**
- **Bubbles** (Comic Neue)
- **Terminal** (JetBrains Mono)

The Bubbles and Terminal themes load free fonts from Google Fonts and fall back to system fonts when offline. Reload the OBS browser source after changing the theme.

The overlay URL contains a random token, so OBS does not need to log in to the web UI. Use the **Regenerate token** button next to the URL to invalidate old URLs.

## Flags

- `-uiaddr=host:port` — address for the web UI. Default: `0.0.0.0:8765`.
- `-open=false` — do not open the UI in the default browser on startup. Default: `true`.

## Building

Requirements:

- Go 1.24 or newer

Build:

```sh
go build .
```

## TODO
- Improve the web UI for the ffmpeg logs.
- Find a better way to handle pause/resume of the destinations.
- The unified chat implementation and overlay needs more testing for bugs and unique cases.
- Probably should use a ring buffer for chat history.
- The chat overlay URL is built from the request Host, so an auto-opened 127.0.0.1 UI produces a loopback-only URL.
- Implement user defined ffmpeg options. (in the web UI too)
- Check [@cyberofficial](https://github.com/cyberofficial)'s security reports.
- OBS disconnecting closes the origin's FFmpeg process, consinder restarting after only closing it if the user presses stop.
- Add re-enconding options ???
