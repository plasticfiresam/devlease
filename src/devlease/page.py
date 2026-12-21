"""The offline dashboard, built from web/ before packaging."""
from importlib.resources import files

PAGE = files(__package__).joinpath("dashboard.html").read_bytes()
