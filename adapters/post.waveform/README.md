# post.waveform@1

This adapter reads Spectre 26.1 databases via `cdspythonsrr.core.pysrr` in the vendor Python runtime. It accepts declarative requests only. Install the manifest, `run.py` and `extract.py` together in a trusted adapter directory. Advertise the same `spectre@26.1` tool resource as `sim.spectre`.

Copy [the launcher example](spectre261-waveform-sandbox.example) to the path in `WAVEFORM_BIN` and adjust its fixed runtime, reader and offline license paths. Verify that the isolated runtime can import SRR and NumPy. The launcher runs a fixed reader with networking disabled, the database mounted read-only at `/raw` and only the post-processing workspace persisted. Use `WAVEFORM_LAUNCHER_MODE=direct` only for trusted local tests with a Python executable. Never expose launcher settings to task parameters.

## Inputs

Supply exactly one of these sources.

- `--in raw=node:sim.spectre/tsk_example/raw` uses a same-node hard-linked snapshot of a completed directory. For an archive, use the `raw.tar.gz` reference instead. The server unpacks the archive.
- `--set live_task=node/tsk_example` reads a transient analysis from the same user's running or just-completed simulation. This is a single read. Retry if `summary.ready` is false. The live directory may disappear at completion under archive or discard mode. Use `raw_mode=dir` for continued access.

## Commands

```sh
seancer run post.waveform@1 --set live_task=node/tsk_example --set op=list --set 'pattern=out*'
seancer run post.waveform@1 --in raw=node:sim.spectre/tsk_example/raw \
  --set op=summary --set analysis=ac --set 'signals=["out"]'
seancer run post.waveform@1 --in raw=node:sim.spectre/tsk_example/raw \
  --set op=slice --set analysis=tran --set 'signals=["out"]' \
  --set x_min=0 --set x_max=1e-6 --set mode=envelope --set points=2000 --set format=npz
seancer result node/tsk_reader --fetch data -o ./samples
```

- `list` reports datasets, matching signal counts and up to 256 names across datasets. `pattern` is a glob. Live reads expose only datasets of type `tran`.
- `summary` accepts an exact analysis name or unique prefix. By default it summarizes the first 32 signals and flags truncation. Specify up to 64 names. Statistics include finite ranges across iterations, including magnitude, dB and phase for complex values. Scalars use a one-point axis. Select one sweep with a one-based `iteration`.
- `slice` requires signal names. It filters the inclusive x range before sampling. `raw` keeps every point, `uniform` interpolates on an evenly spaced grid, and the default `envelope` keeps ordered extrema per bucket (magnitude for complex signals). The default is 2,000 points per curve, configurable from 2 to 200,000.
- NPZ uses `curve0_x`, `curve0_y`, `curve0_meta` and subsequent numbered keys. Each metadata value is a JSON string including the signal and iteration. Complex arrays retain their native values. CSV uses one row per sample with real value or `re,im,mag_db,phase_deg` columns. For multiple curves select an iteration or use NPZ.
- `max_output_mb` may lower the site ceiling (`WAVEFORM_MAX_OUTPUT_MB`, default 50 MiB). Narrow the window or select fewer signals if the output or 64 KiB summary limit is reached.

Run `python3 test_adapter.py` with NumPy for local tests. Fixtures supply synthetic SRR responses without a simulator or a license.
