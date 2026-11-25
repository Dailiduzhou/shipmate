import os

from flask import Flask, jsonify, request
from flask_sqlalchemy import SQLAlchemy

app = Flask(__name__)
app.config["SQLALCHEMY_DATABASE_URI"] = os.environ.get(
    "SQLALCHEMY_DATABASE_URI", "sqlite:///dev.db"
)
db = SQLAlchemy(app)


class Task(db.Model):
    id = db.Column(db.Integer, primary_key=True)
    title = db.Column(db.Text, nullable=False)


db.create_all()


@app.route("/livez")
def livez():
    return jsonify({"status": "ok"})


@app.route("/api/v1/tasks", methods=["GET", "POST"])
def tasks():
    if request.method == "POST":
        task = Task(title=request.json["title"])
        db.session.add(task)
        db.session.commit()
    return jsonify([t.title for t in Task.query.all()])
