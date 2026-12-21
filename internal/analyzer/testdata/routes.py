import argparse
import warnings
from fastapi import FastAPI, APIRouter
from flask import Flask
from django.views.decorators.http import require_GET
from typing_extensions import deprecated

app = FastAPI()
router = APIRouter()
flask_app = Flask(__name__)

@app.get("/hello")
async def hello():
    return "hello"

@router.post("/queue")
def post_job():
    return "queued"

@flask_app.route("/ping")
def ping():
    return "pong"

@require_GET
def index(request):
    return "ok"

class Service:
    @deprecated("use send")
    def old(self):
        return "old"

    def send(self):
        def normalize():
            return "normalized"
        return normalize()

def warned():
    warnings.warn("old API", category=DeprecationWarning)

def by_instance():
    warnings.warn(DeprecationWarning("old API"))

def literal():
    return "DeprecationWarning @deprecated"

def documented():
    """Old interface. @deprecated Use hello."""
    return 0

@cache.get("value")
def cached():
    return "cached"

@rpc.method
def remote_method():
    return 1

def cli_args():
    return argparse.ArgumentParser()

def launch():
    return "start"

if __name__ == "__main__":
    launch()
