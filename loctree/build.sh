#!/bin/sh
go build -trimpath -ldflags="-s -w" -o loctree .
