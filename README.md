## About
A simple application that uses your local FFmpeg to receive a stream from OBS and push it to multiple platforms like youtube, twitch, kick, etc... anything that uses RTMP really.

## Major change
This doesn't use fyne for UI anymore, now its using go templates to create a web UI located at `http://0.0.0.0:8765/` by default.

## Usage
### Requirements
- Have enough bandwidth to stream to multiple services at the same time.
- Have `FFmpeg` installed.
- Have `OBS` or other similar software that uses RTMP installed.

### OBS settings
- Go to OBS Stream settings. 
- As Service select Custom.
- On the Server put `rtmp://127.0.0.1:1935/live/`.
- On Stream Key put `test`. 

### FFmultistream
- When you start FFmultistream it should open `http://127.0.0.1:8765` on your default browser. The **username** and **password** should be shown in the terminal on the **first** run.
- Click the `+` button next to `DESTINATIONS` to add the RTMP addresses and Keys for every service you want to push your stream to.
- Press the Start button to start ffmpeg.
- Press Start Streaming in OBS.
- You can toggle the destinations you want to stream on/off by clicking the pause/resume button.
- When you finish streaming, first stop the stream from OBS and then click the Stop button in the web UI to properly end a stream, otherwise some services might think your stream dropped instead of ended.
- The config file can be found in `~/.config/FFmultistream/config.toml`.

FFmpeg listener will receive your OBS stream and then push it as is to all the services you have added, might need to wait a few seconds before the services start receiving your stream.

### Unified chat (Twitch + YouTube)
The **Chat** tab combines Twitch and YouTube live chat in one feed, with each message tagged by platform.

- **Twitch**: enter a channel name (or a `twitch.tv` URL). Public chat is read anonymously over IRC, so no Twitch login or token is needed.
- **YouTube**: enter the live video URL/ID and a **YouTube Data API v3** key. Enable the *YouTube Data API v3* in Google Cloud and create an API key. The key is stored in `config.toml`; chat polling consumes API quota.
- YouTube chat only works while the video is live and its live chat is available.
- **Emotes**: enable 7TV, BTTV and/or FFZ under **Chat Settings**. Global and channel emotes are matched in both the chat feed and the OBS overlay. 7TV and BTTV channel emotes are loaded once Twitch connects and reports the channel ID; FFZ uses the same lookup endpoint.
- Connection state for each source is shown above the feed. Changing a source restarts the connectors immediately; overlay-only and emote-toggle changes do not.

#### OBS browser source
1. Open **Chat**, click **Chat Settings**, and copy the **OBS browser source** URL.
2. In OBS, add a **Browser** source and paste the URL.
3. Set the width/height to your canvas and leave the background transparent. Messages render bottom-up with the labels and author on one line and the message below, capped at the most recent 15.
4. Choose an **OBS overlay theme**: **Default**, **Chat bubbles**, or **Linux terminal**. Reload the browser source after changing it. The bubble and terminal themes load free fonts from Google Fonts and fall back to system fonts when offline.

The overlay URL contains a random token, so it works without logging in to the web UI. Use **Regenerate overlay token** to invalidate old URLs. Backlog messages from YouTube are suppressed on the overlay so going live does not dump old chat on screen.

### Flags
- `-open=false` to stop it from opening the browser, it's true by default.
- `-uiaddr=(host:port)` to bind the web UI to host:port of your choice, it's `0.0.0.0:8765` by deefault.

### Notes
Make sure to start the FFmpeg first via the Start button and then start your stream from from OBS otherwhise OBS will not find the listener.  
When running from a remote location make sure you configure the host:port for both the web UI and the ffmpeg Origin (you can even have multiple origins too by clicking the `+` button next to `ORIGINS`.


## Building
### Requirements
- go 1.24 or newer

### Build
Just build it `go build .`

