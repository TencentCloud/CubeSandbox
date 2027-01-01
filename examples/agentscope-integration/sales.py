"""Runs inside the sandbox. Only the Python standard library is needed."""

import csv
import json
import os
from pathlib import Path


def summarize(rows, region):
    units = revenue = 0
    for row in csv.DictReader(rows):
        if row["region"] == region:
            quantity = int(row["units"])
            units += quantity
            revenue += quantity * int(row["unit_cents"])
    return {"region": region, "units": units, "revenue_cents": revenue}


if __name__ == "__main__":
    with Path(__file__).with_name("sales.csv").open(encoding="utf-8", newline="") as sales:
        print(json.dumps(summarize(sales, os.environ["REGION"])))
