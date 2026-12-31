"""Synthetic database matching the public reader calls used by extract.py."""
from pathlib import Path


class Signal:
    def __init__(self, value):
        self.value = value

    def getValue(self):
        return self.value


class Dataset:
    def __init__(self, name, fixture):
        self.fixture = fixture
        self.name = name

    def getAnalysisType(self):
        return self.name.split("-")[0]

    def getSignalNameList(self):
        if self.fixture == b"header":
            return []
        if self.fixture in (b"bus", b"large_bus"):
            return ["<0>&" * (3000 if self.fixture == b"bus" else 4000)]
        return ["out"] + ["v%d" % i for i in range(300)] + ["pending", "empty", "info", "gaps", "complex_gaps", "nan_x", "inf_x", "flat_x", "mixed_x"]

    def evalSignal(self, sig):
        import numpy as np
        if sig == "empty":
            return Signal([])
        if sig == "info":
            return Signal("description")
        if sig == "pending":
            return Signal(None)
        if self.name == "dcOp-dc":
            return Signal(1.5)
        if self.name == "loop-margin.stb":
            return Signal(1+2j)
        y = np.array([0., 1., 9., -5., 1., 2.])
        if self.name == "ac-ac":
            y = y + 1j
        curve = dict(x=np.arange(6.), y=y, xname="time", yname=sig, xunit="s",
                     yunit="V", valuetype="complex" if np.iscomplexobj(y) else "real")
        if sig in ("gaps", "complex_gaps"):
            y = np.array([np.nan, 20., 3., np.inf, np.nan, -np.inf])
            curve["y"] = y + 1j if sig == "complex_gaps" else y
        if sig.endswith("_x"):
            curve["x"][2] = {"nan_x": np.nan, "inf_x": np.inf, "flat_x": 1., "mixed_x": -1.}[sig]
        if self.name == "scalar-mc":
            return Signal(dict(curve, xname="iteration", x=np.arange(1, 7)))
        if self.name == "mc-sweep":
            return Signal([dict(curve, y=y*i, par_var=["iteration"], par_val=[i], corner="demo")
                           for i in (1, 2, 3)])
        return Signal(curve)


class pysrr:
    class srrDataBase:
        def __init__(self, raw):
            self.file = Path(raw) / "tran.tran"

        def isValid(self):
            if "_internal/pinned/" in str(self.file):
                assert self.file.stat().st_nlink >= 2
            return self.file.is_file()

        def dataSetNameList(self):
            return ["dcOp-dc", "dc-sweep", "loop-margin.stb", "ac-ac", "mc-sweep", "scalar-mc", "tran-tran"]

        def getDataSet(self, name):
            return Dataset(name, self.file.read_bytes())
