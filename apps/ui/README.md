# Seancer Web Sidebar

Run `seancer ui --panel` in a terminal and paste the printed URL into an editor web preview panel or browser sidebar while keeping the terminal open. The `?shell=panel` query parameter preserves the compact layout, and the page clears the URL fragment carrying the session secret after initial load. Do not share the full URL. Open the new URL whenever the server restarts.

The desktop shell and web UI share `ui-prefs.json` when running on the same machine with the same state directory. When accessed over SSH, preferences are stored on the remote machine running the CLI.

## Using Over SSH

Run the following command on your local machine, replacing `user@host` with the remote host:

```sh
ssh -t -L 127.0.0.1:8765:127.0.0.1:8765 user@host 'seancer ui --panel --listen 127.0.0.1:8765'
```

Open the URL printed in the terminal inside your local sidebar. If the port is already in use, change all three port numbers together to another free port. Close the SSH session when finished.
