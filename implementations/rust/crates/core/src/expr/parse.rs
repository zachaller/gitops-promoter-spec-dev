//! Lexer and parser of the expression language (EXPR-1 .. EXPR-3).

#[derive(Clone, Debug, PartialEq)]
pub enum Expr {
    Nil,
    Bool(bool),
    Int(i64),
    Float(f64),
    Str(String),
    Ident(String),
    /// `#` (current element of a predicate).
    Pointer,
    Unary(String, Box<Expr>),
    Binary(String, Box<Expr>, Box<Expr>),
    Ternary(Box<Expr>, Box<Expr>, Box<Expr>),
    Let(String, Box<Expr>, Box<Expr>),
    /// `a.b` / `a?.b` / `a["b"]` with a constant name.
    Member {
        obj: Box<Expr>,
        name: String,
        optional: bool,
    },
    /// `a[i]` / `a?.[i]`.
    Index {
        obj: Box<Expr>,
        idx: Box<Expr>,
        optional: bool,
    },
    Slice {
        obj: Box<Expr>,
        from: Option<Box<Expr>>,
        to: Option<Box<Expr>>,
    },
    /// Function call `f(args)`.
    Call {
        name: String,
        args: Vec<Expr>,
    },
    /// Method call `obj.m(args)`.
    Method {
        obj: Box<Expr>,
        name: String,
        args: Vec<Expr>,
        optional: bool,
    },
    List(Vec<Expr>),
    Map(Vec<(String, Expr)>),
    Closure(Box<Expr>),
}

#[derive(Clone, Debug, PartialEq)]
enum Tok {
    Int(i64),
    Float(f64),
    Str(String),
    Ident(String),
    Op(&'static str),
    Eof,
}

const OPS: &[&str] = &[
    "not in", "??", "?.", "..", "==", "!=", "<=", ">=", "&&", "||", "**", "<", ">", "!", "?", ":", ".", "+", "-", "*",
    "/", "%", "^", "|", ",", "(", ")", "[", "]", "{", "}", "#", "=", ";",
];

fn lex(src: &str) -> Result<Vec<(Tok, usize)>, String> {
    let b = src.as_bytes();
    let mut i = 0;
    let mut out = Vec::new();
    'outer: while i < b.len() {
        let c = b[i];
        if c.is_ascii_whitespace() {
            i += 1;
            continue;
        }
        let start = i;
        // numbers
        if c.is_ascii_digit() || (c == b'.' && i + 1 < b.len() && b[i + 1].is_ascii_digit() && !prev_is_value(&out)) {
            let mut j = i;
            let is_hex = src[i..].starts_with("0x") || src[i..].starts_with("0X");
            let is_bin = src[i..].starts_with("0b") || src[i..].starts_with("0B");
            let is_oct = src[i..].starts_with("0o") || src[i..].starts_with("0O");
            if is_hex || is_bin || is_oct {
                j += 2;
                while j < b.len() && (b[j].is_ascii_hexdigit() || b[j] == b'_') {
                    j += 1;
                }
                let digits: String = src[i + 2..j].chars().filter(|c| *c != '_').collect();
                let radix = if is_hex {
                    16
                } else if is_bin {
                    2
                } else {
                    8
                };
                let v = i64::from_str_radix(&digits, radix).map_err(|_| format!("invalid number {}", &src[i..j]))?;
                out.push((Tok::Int(v), start));
                i = j;
                continue;
            }
            let mut is_float = false;
            while j < b.len() && (b[j].is_ascii_digit() || b[j] == b'_') {
                j += 1;
            }
            if j < b.len() && b[j] == b'.' && !(j + 1 < b.len() && b[j + 1] == b'.') {
                // `1.5` but not `1..3`; also not `1.foo`
                if j + 1 < b.len() && b[j + 1].is_ascii_digit() {
                    is_float = true;
                    j += 1;
                    while j < b.len() && (b[j].is_ascii_digit() || b[j] == b'_') {
                        j += 1;
                    }
                } else if j + 1 >= b.len() || !b[j + 1].is_ascii_alphabetic() {
                    is_float = true;
                    j += 1;
                }
            }
            if j < b.len() && (b[j] == b'e' || b[j] == b'E') {
                let mut k = j + 1;
                if k < b.len() && (b[k] == b'+' || b[k] == b'-') {
                    k += 1;
                }
                if k < b.len() && b[k].is_ascii_digit() {
                    is_float = true;
                    j = k;
                    while j < b.len() && b[j].is_ascii_digit() {
                        j += 1;
                    }
                }
            }
            let text: String = src[i..j].chars().filter(|c| *c != '_').collect();
            if is_float {
                out.push((Tok::Float(text.parse().map_err(|_| format!("invalid float literal {text}"))?), start));
            } else {
                match text.parse::<i64>() {
                    Ok(v) => out.push((Tok::Int(v), start)),
                    Err(_) => {
                        out.push((Tok::Float(text.parse().map_err(|_| format!("invalid number {text}"))?), start))
                    }
                }
            }
            i = j;
            continue;
        }
        if c == b'"' || c == b'\'' {
            let (s, n) = lex_string(&src[i..], c as char)?;
            out.push((Tok::Str(s), start));
            i += n;
            continue;
        }
        if c == b'`' {
            let end = src[i + 1..].find('`').ok_or("unterminated raw string")? + i + 1;
            out.push((Tok::Str(src[i + 1..end].to_string()), start));
            i = end + 1;
            continue;
        }
        if c.is_ascii_alphabetic() || c == b'_' || c == b'$' || c >= 0x80 {
            let mut j = i;
            while j < b.len() && (b[j].is_ascii_alphanumeric() || b[j] == b'_' || b[j] == b'$' || b[j] >= 0x80) {
                j += 1;
            }
            let word = &src[i..j];
            // `not in`
            if word == "not" {
                let rest = &src[j..];
                let t = rest.trim_start();
                if t.starts_with("in") && !t[2..].starts_with(|c: char| c.is_alphanumeric() || c == '_') {
                    out.push((Tok::Op("not in"), start));
                    i = j + (rest.len() - t.len()) + 2;
                    continue;
                }
            }
            out.push((Tok::Ident(word.to_string()), start));
            i = j;
            continue;
        }
        for op in OPS {
            if *op == "not in" {
                continue;
            }
            if src[i..].starts_with(op) {
                // `?.` followed by a digit is `?` then `.5`
                if *op == "?." && i + 2 < b.len() && b[i + 2].is_ascii_digit() {
                    continue;
                }
                out.push((Tok::Op(op), start));
                i += op.len();
                continue 'outer;
            }
        }
        return Err(format!("unexpected token {:?} at position {}", src[i..].chars().next().unwrap(), i));
    }
    out.push((Tok::Eof, src.len()));
    Ok(out)
}

fn prev_is_value(out: &[(Tok, usize)]) -> bool {
    matches!(
        out.last(),
        Some((
            Tok::Ident(_) | Tok::Int(_) | Tok::Float(_) | Tok::Str(_) | Tok::Op(")") | Tok::Op("]") | Tok::Op("}"),
            _
        ))
    )
}

fn lex_string(s: &str, q: char) -> Result<(String, usize), String> {
    let mut out = String::new();
    let mut it = s.char_indices().skip(1);
    while let Some((i, c)) = it.next() {
        if c == q {
            return Ok((out, i + 1));
        }
        if c == '\\' {
            let (_, e) = it.next().ok_or("unterminated string")?;
            match e {
                'n' => out.push('\n'),
                't' => out.push('\t'),
                'r' => out.push('\r'),
                'a' => out.push('\x07'),
                'b' => out.push('\x08'),
                'f' => out.push('\x0c'),
                'v' => out.push('\x0b'),
                '\\' => out.push('\\'),
                '"' => out.push('"'),
                '\'' => out.push('\''),
                '`' => out.push('`'),
                'x' | 'u' | 'U' => {
                    let n = match e {
                        'x' => 2,
                        'u' => 4,
                        _ => 8,
                    };
                    let mut v = 0u32;
                    for _ in 0..n {
                        let (_, d) = it.next().ok_or("invalid escape")?;
                        v = v * 16 + d.to_digit(16).ok_or("invalid escape")?;
                    }
                    out.push(char::from_u32(v).ok_or("invalid escape")?);
                }
                '0'..='7' => {
                    let mut v = e.to_digit(8).unwrap();
                    for _ in 0..2 {
                        let (_, d) = it.next().ok_or("invalid escape")?;
                        v = v * 8 + d.to_digit(8).ok_or("invalid escape")?;
                    }
                    out.push(char::from_u32(v).ok_or("invalid escape")?);
                }
                other => return Err(format!("invalid char escape \\{other}")),
            }
            continue;
        }
        out.push(c);
    }
    Err("literal not terminated".into())
}

/// Predicate-taking built-ins: their second argument is a closure.
pub const PREDICATE_FUNCS: &[&str] = &[
    "all",
    "none",
    "any",
    "one",
    "filter",
    "map",
    "count",
    "find",
    "findIndex",
    "findLast",
    "findLastIndex",
    "groupBy",
    "sortBy",
    "sum",
    "reduce",
];

struct P {
    toks: Vec<(Tok, usize)>,
    pos: usize,
    closure_depth: usize,
}

pub fn parse(src: &str) -> Result<Expr, String> {
    let toks = lex(src)?;
    let mut p = P { toks, pos: 0, closure_depth: 0 };
    let e = p.full()?;
    if p.peek() != &Tok::Eof {
        return Err(format!("unexpected token {} (position {})", p.tok_text(), p.toks[p.pos].1));
    }
    Ok(e)
}

fn binary_prec(op: &str) -> Option<(u8, bool)> {
    // (precedence, right-associative)
    Some(match op {
        "|" => (5, false),
        "or" | "||" => (10, false),
        "and" | "&&" => (15, false),
        "==" | "!=" | "<" | ">" | "<=" | ">=" | "in" | "not in" | "matches" | "contains" | "startsWith"
        | "endsWith" => (20, false),
        ".." => (25, false),
        "+" | "-" => (30, false),
        "*" | "/" | "%" => (60, false),
        "**" | "^" => (100, true),
        "??" => (200, false),
        _ => return None,
    })
}

impl P {
    fn peek(&self) -> &Tok {
        &self.toks[self.pos].0
    }
    fn next(&mut self) -> Tok {
        let t = self.toks[self.pos].0.clone();
        if self.pos + 1 < self.toks.len() {
            self.pos += 1;
        }
        t
    }
    fn tok_text(&self) -> String {
        match self.peek() {
            Tok::Int(i) => i.to_string(),
            Tok::Float(f) => f.to_string(),
            Tok::Str(s) => format!("{s:?}"),
            Tok::Ident(s) => s.clone(),
            Tok::Op(o) => o.to_string(),
            Tok::Eof => "EOF".into(),
        }
    }
    fn is_op(&self, op: &str) -> bool {
        matches!(self.peek(), Tok::Op(o) if *o == op)
    }
    fn expect(&mut self, op: &str) -> Result<(), String> {
        if self.is_op(op) {
            self.next();
            Ok(())
        } else {
            Err(format!("unexpected token {} (expected {op}, position {})", self.tok_text(), self.toks[self.pos].1))
        }
    }

    /// Lowest level: `let`, ternary.
    fn full(&mut self) -> Result<Expr, String> {
        if matches!(self.peek(), Tok::Ident(s) if s == "let") {
            self.next();
            let name = match self.next() {
                Tok::Ident(n) => n,
                _ => return Err("expected variable name after let".into()),
            };
            self.expect("=")?;
            let v = self.full()?;
            self.expect(";")?;
            let body = self.full()?;
            return Ok(Expr::Let(name, Box::new(v), Box::new(body)));
        }
        let cond = self.binary(0)?;
        if self.is_op("?") {
            self.next();
            if self.is_op(":") {
                // elvis `a ?: b`
                self.next();
                let b = self.full()?;
                return Ok(Expr::Binary("?:".into(), Box::new(cond), Box::new(b)));
            }
            let a = self.full()?;
            self.expect(":")?;
            let b = self.full()?;
            return Ok(Expr::Ternary(Box::new(cond), Box::new(a), Box::new(b)));
        }
        Ok(cond)
    }

    fn peek_binop(&self) -> Option<String> {
        match self.peek() {
            Tok::Op(o) => binary_prec(o).map(|_| o.to_string()),
            Tok::Ident(w)
                if matches!(w.as_str(), "or" | "and" | "in" | "matches" | "contains" | "startsWith" | "endsWith") =>
            {
                Some(w.clone())
            }
            _ => None,
        }
    }

    fn binary(&mut self, min: u8) -> Result<Expr, String> {
        let mut lhs = self.unary()?;
        while let Some(op) = self.peek_binop() {
            let (prec, right) = binary_prec(&op).unwrap();
            if prec < min {
                break;
            }
            self.next();
            if op == "|" {
                let rhs = self.postfix_primary()?;
                lhs = match rhs {
                    Expr::Call { name, mut args } => {
                        args.insert(0, lhs);
                        Expr::Call { name, args }
                    }
                    Expr::Ident(name) => Expr::Call { name, args: vec![lhs] },
                    _ => return Err("expected function call after pipe".into()),
                };
                continue;
            }
            let rhs = self.binary(if right { prec } else { prec + 1 })?;
            let op = match op.as_str() {
                "||" => "or".to_string(),
                "&&" => "and".to_string(),
                "^" => "**".to_string(),
                _ => op,
            };
            lhs = Expr::Binary(op, Box::new(lhs), Box::new(rhs));
        }
        Ok(lhs)
    }

    fn unary(&mut self) -> Result<Expr, String> {
        match self.peek().clone() {
            Tok::Op("!") => {
                self.next();
                Ok(Expr::Unary("!".into(), Box::new(self.binary(50)?)))
            }
            Tok::Ident(w) if w == "not" => {
                self.next();
                Ok(Expr::Unary("!".into(), Box::new(self.binary(50)?)))
            }
            Tok::Op("-") => {
                self.next();
                let e = self.binary(90)?;
                Ok(match e {
                    Expr::Int(i) => Expr::Int(-i),
                    Expr::Float(f) => Expr::Float(-f),
                    e => Expr::Unary("-".into(), Box::new(e)),
                })
            }
            Tok::Op("+") => {
                self.next();
                Ok(Expr::Unary("+".into(), Box::new(self.binary(90)?)))
            }
            _ => self.postfix_primary(),
        }
    }

    fn postfix_primary(&mut self) -> Result<Expr, String> {
        let mut e = self.primary()?;
        loop {
            if self.is_op(".") || self.is_op("?.") {
                let optional = self.is_op("?.");
                self.next();
                if optional && self.is_op("[") {
                    self.next();
                    let idx = self.full()?;
                    self.expect("]")?;
                    e = Expr::Index { obj: Box::new(e), idx: Box::new(idx), optional: true };
                    continue;
                }
                let name = match self.next() {
                    Tok::Ident(n) => n,
                    _ => return Err(format!("expected name after . (position {})", self.toks[self.pos].1)),
                };
                if self.is_op("(") {
                    self.next();
                    let args = self.args(None)?;
                    e = Expr::Method { obj: Box::new(e), name, args, optional };
                } else {
                    e = Expr::Member { obj: Box::new(e), name, optional };
                }
            } else if self.is_op("[") {
                self.next();
                if self.is_op(":") {
                    self.next();
                    let to = if self.is_op("]") { None } else { Some(Box::new(self.full()?)) };
                    self.expect("]")?;
                    e = Expr::Slice { obj: Box::new(e), from: None, to };
                    continue;
                }
                let idx = self.binary(0)?;
                if self.is_op(":") {
                    self.next();
                    let to = if self.is_op("]") { None } else { Some(Box::new(self.full()?)) };
                    self.expect("]")?;
                    e = Expr::Slice { obj: Box::new(e), from: Some(Box::new(idx)), to };
                    continue;
                }
                self.expect("]")?;
                e = match idx {
                    Expr::Str(s) => Expr::Member { obj: Box::new(e), name: s, optional: false },
                    idx => Expr::Index { obj: Box::new(e), idx: Box::new(idx), optional: false },
                };
            } else {
                break;
            }
        }
        Ok(e)
    }

    fn args(&mut self, func: Option<&str>) -> Result<Vec<Expr>, String> {
        let mut args = Vec::new();
        let pred = func.map(|f| PREDICATE_FUNCS.contains(&f)).unwrap_or(false);
        while !self.is_op(")") {
            if pred && args.len() == 1 {
                // predicate: `{ ... }` or a bare expression
                self.closure_depth += 1;
                let body = if self.is_op("{") {
                    self.next();
                    let b = self.full()?;
                    self.expect("}")?;
                    b
                } else {
                    self.full()?
                };
                self.closure_depth -= 1;
                args.push(Expr::Closure(Box::new(body)));
            } else {
                args.push(self.full()?);
            }
            if self.is_op(",") {
                self.next();
            } else if !self.is_op(")") {
                return Err(format!(
                    "unexpected token {} (expected , or ), position {})",
                    self.tok_text(),
                    self.toks[self.pos].1
                ));
            }
        }
        self.expect(")")?;
        Ok(args)
    }

    fn primary(&mut self) -> Result<Expr, String> {
        let pos = self.toks[self.pos].1;
        match self.next() {
            Tok::Int(i) => Ok(Expr::Int(i)),
            Tok::Float(f) => Ok(Expr::Float(f)),
            Tok::Str(s) => Ok(Expr::Str(s)),
            Tok::Ident(w) => match w.as_str() {
                "true" => Ok(Expr::Bool(true)),
                "false" => Ok(Expr::Bool(false)),
                "nil" => Ok(Expr::Nil),
                _ => {
                    if self.is_op("(") {
                        self.next();
                        let args = self.args(Some(&w))?;
                        Ok(Expr::Call { name: w, args })
                    } else {
                        Ok(Expr::Ident(w))
                    }
                }
            },
            Tok::Op("#") => {
                if self.closure_depth == 0 {
                    return Err(format!("cannot use pointer accessor outside predicate (position {pos})"));
                }
                Ok(Expr::Pointer)
            }
            Tok::Op(".") => {
                if self.closure_depth == 0 {
                    return Err(format!("unexpected token . (position {pos})"));
                }
                match self.next() {
                    Tok::Ident(n) => Ok(Expr::Member { obj: Box::new(Expr::Pointer), name: n, optional: false }),
                    _ => Err(format!("expected name after . (position {pos})")),
                }
            }
            Tok::Op("(") => {
                let e = self.full()?;
                self.expect(")")?;
                Ok(e)
            }
            Tok::Op("[") => {
                let mut items = Vec::new();
                while !self.is_op("]") {
                    items.push(self.full()?);
                    if self.is_op(",") {
                        self.next();
                    } else if !self.is_op("]") {
                        return Err(format!(
                            "unexpected token {} (expected , or ], position {})",
                            self.tok_text(),
                            self.toks[self.pos].1
                        ));
                    }
                }
                self.expect("]")?;
                Ok(Expr::List(items))
            }
            Tok::Op("{") => {
                let mut entries = Vec::new();
                while !self.is_op("}") {
                    let key = match self.next() {
                        Tok::Ident(k) => k,
                        Tok::Str(k) => k,
                        Tok::Int(i) => i.to_string(),
                        _ => return Err(format!("a map key must be a quoted string, a number, a identifier, or an expression enclosed in parentheses (position {})", self.toks[self.pos].1)),
                    };
                    self.expect(":")?;
                    let v = self.full()?;
                    entries.push((key, v));
                    if self.is_op(",") {
                        self.next();
                    } else if !self.is_op("}") {
                        return Err(format!(
                            "unexpected token {} (expected , or }}, position {})",
                            self.tok_text(),
                            self.toks[self.pos].1
                        ));
                    }
                }
                self.expect("}")?;
                Ok(Expr::Map(entries))
            }
            Tok::Eof => Err("unexpected end of expression".into()),
            Tok::Op(o) => Err(format!("unexpected token {o} (position {pos})")),
        }
    }
}
