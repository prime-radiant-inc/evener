import re,sys,collections
def gist(d):
    d=re.sub(r'"[^"\n]*"',lambda m:m[0] if re.match(r'^"[a-z]+"$',m[0]) else '""',d)
    n=r'[\w.+-]*\d[\w.+-]*'
    d=re.sub(r'[^\s"]*/[^\s"]*',lambda m:re.sub(n,'*',m[0]),d)
    return re.sub(n,'#',d)[:160]
allk={}
for name,f in [a.split("=") for a in sys.argv[1:]]:
    k=collections.defaultdict(set); fam=collections.defaultdict(set); seed=None; seen=set(); cpu=0
    for l in open(f,errors="replace"):
        m=re.match(r'seed (\d+)',l)
        if m: seed=int(m[1]); seen=set(); continue
        m=re.match(r'cpu ([\d.]+) ([\d.]+)',l)
        if m: cpu=float(m[1])+float(m[2])
        m=re.match(r'\s+[\d.]+s (\w+): (.*)',l)
        if m and not l.strip().startswith("known") and m[1] not in seen:
            seen.add(m[1]); k[m[1]+": "+gist(m[2])].add(seed); 
    allk[name]=k
    print(f"== {name}: cpu {cpu:.0f}s, distinct {len(k)}, failing seeds {len(set().union(*k.values()) if k else [])}, distinct per CPU hour {len(k)/cpu*3600 if cpu else 0:.0f}")
    for g,s in sorted(k.items(),key=lambda x:-len(x[1])): print("  ",len(s),g[:150])
